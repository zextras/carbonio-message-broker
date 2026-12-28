// SPDX-FileCopyrightText: 2026 Zextras <https://www.zextras.com>
//
// SPDX-License-Identifier: AGPL-3.0-only

package tests

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

type loadConfig struct {
	urls        func() []string
	queues      []string
	queueType   string
	rate        int
	size        int
	maxInFlight int
}

type loadStats struct {
	Published, Confirmed, Nacked, Consumed, Duplicates, Lost int
	Reconnects                                               int
	PublishRate, ConsumeRate                                 float64
	ConfirmP50, ConfirmP99, EndToEndP50, EndToEndP99         time.Duration
	MaxConfirmGap                                            time.Duration
}

func (s loadStats) String() string {
	return fmt.Sprintf("published %d confirmed %d consumed %d lost %d dup %d | %.0f/%.0f msg/s | confirm p50 %s p99 %s | e2e p50 %s p99 %s | gap %s | reconnects %d",
		s.Published, s.Confirmed, s.Consumed, s.Lost, s.Duplicates, s.PublishRate, s.ConsumeRate,
		s.ConfirmP50.Round(10*time.Microsecond), s.ConfirmP99.Round(10*time.Microsecond),
		s.EndToEndP50.Round(10*time.Microsecond), s.EndToEndP99.Round(10*time.Microsecond),
		s.MaxConfirmGap.Round(time.Millisecond), s.Reconnects)
}

type load struct {
	cfg        loadConfig
	ctx        context.Context
	stop       context.CancelFunc
	started    time.Time
	stopped    time.Time
	wg         sync.WaitGroup
	reconnects atomic.Int64
	queues     []*queueLoad
}

type queueLoad struct {
	name string

	mu             sync.Mutex
	nextID         int64
	published      int
	confirmed      map[int64]bool
	nacked         int
	consumed       map[int64]int
	confirmLatency []time.Duration
	endToEnd       []time.Duration
	lastConfirm    time.Time
	maxGap         time.Duration
}

func startLoad(cfg loadConfig) *load {
	if cfg.maxInFlight == 0 {
		cfg.maxInFlight = 500
	}
	ctx, cancel := context.WithCancel(context.Background())
	l := &load{cfg: cfg, ctx: ctx, stop: cancel, started: time.Now()}
	for i, name := range cfg.queues {
		q := &queueLoad{name: name, confirmed: map[int64]bool{}, consumed: map[int64]int{}}
		l.queues = append(l.queues, q)
		l.declare(name)
		l.wg.Go(func() { l.consume(q, i) })
		l.wg.Go(func() { l.produce(q, i) })
	}
	return l
}

func (l *load) declare(queue string) {
	args := amqp.Table{}
	if l.cfg.queueType != "" {
		args["x-queue-type"] = l.cfg.queueType
	}
	for attempt := 0; ; attempt++ {
		conn, err := amqp.Dial(l.url(attempt))
		if err == nil {
			ch, err := conn.Channel()
			if err == nil {
				_, err = ch.QueueDeclare(queue, true, false, false, false, args)
			}
			_ = conn.Close()
			if err == nil {
				return
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func (l *load) url(attempt int) string {
	urls := l.cfg.urls()
	if len(urls) == 0 {
		return "amqp://unreachable"
	}
	return urls[attempt%len(urls)]
}

func (l *load) dial(attempt int) (*amqp.Connection, *amqp.Channel, error) {
	conn, err := amqp.DialConfig(l.url(attempt), amqp.Config{Heartbeat: 5 * time.Second, Dial: amqp.DefaultDial(2 * time.Second)})
	if err != nil {
		return nil, nil, err
	}
	ch, err := conn.Channel()
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return conn, ch, nil
}

func (l *load) produce(q *queueLoad, offset int) {
	payload := make([]byte, l.cfg.size)
	perQueueRate := float64(l.cfg.rate) / float64(len(l.cfg.queues))
	for attempt := offset; l.ctx.Err() == nil; attempt++ {
		conn, ch, err := l.dial(attempt)
		if err != nil {
			time.Sleep(200 * time.Millisecond)
			continue
		}
		if attempt != offset {
			l.reconnects.Add(1)
		}
		l.publishUntilClosed(q, conn, ch, payload, perQueueRate)
		_ = conn.Close()
	}
}

func (l *load) publishUntilClosed(q *queueLoad, conn *amqp.Connection, ch *amqp.Channel, payload []byte, rate float64) {
	if err := ch.Confirm(false); err != nil {
		return
	}
	confirms := ch.NotifyPublish(make(chan amqp.Confirmation, l.cfg.maxInFlight))
	closed := conn.NotifyClose(make(chan *amqp.Error, 1))
	channelClosed := ch.NotifyClose(make(chan *amqp.Error, 1))
	inFlight := make(chan struct{}, l.cfg.maxInFlight)
	type sent struct {
		id int64
		at time.Time
	}
	var pendingMu sync.Mutex
	pending := map[uint64]sent{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for c := range confirms {
			pendingMu.Lock()
			s, ok := pending[c.DeliveryTag]
			delete(pending, c.DeliveryTag)
			pendingMu.Unlock()
			if !ok {
				continue
			}
			<-inFlight
			now := time.Now()
			q.mu.Lock()
			if c.Ack {
				q.confirmed[s.id] = true
				q.confirmLatency = append(q.confirmLatency, now.Sub(s.at))
				if !q.lastConfirm.IsZero() && now.Sub(q.lastConfirm) > q.maxGap {
					q.maxGap = now.Sub(q.lastConfirm)
				}
				q.lastConfirm = now
			} else {
				q.nacked++
			}
			q.mu.Unlock()
		}
	}()
	defer func() { _ = ch.Close(); <-done }()

	start, sentCount := time.Now(), 0.0
	for l.ctx.Err() == nil {
		if rate > 0 && sentCount >= time.Since(start).Seconds()*rate {
			time.Sleep(time.Millisecond)
			continue
		}
		select {
		case inFlight <- struct{}{}:
		case <-closed:
			return
		case <-channelClosed:
			return
		case <-l.ctx.Done():
			return
		}
		q.mu.Lock()
		id := q.nextID
		q.nextID++
		q.mu.Unlock()
		now := time.Now()
		tag := ch.GetNextPublishSeqNo()
		pendingMu.Lock()
		pending[tag] = sent{id: id, at: now}
		pendingMu.Unlock()
		err := ch.PublishWithContext(l.ctx, "", q.name, false, false, amqp.Publishing{
			DeliveryMode: amqp.Persistent,
			MessageId:    strconv.FormatInt(id, 10),
			Timestamp:    now,
			Headers:      amqp.Table{"sent-at": now.UnixNano()},
			Body:         payload,
		})
		if err != nil {
			return
		}
		q.mu.Lock()
		q.published++
		q.mu.Unlock()
		sentCount++
	}
}

func (l *load) consume(q *queueLoad, offset int) {
	for attempt := offset + 1; ; attempt++ {
		if l.ctx.Err() != nil && l.drained() {
			return
		}
		conn, ch, err := l.dial(attempt)
		if err != nil {
			time.Sleep(200 * time.Millisecond)
			continue
		}
		if attempt != offset+1 {
			l.reconnects.Add(1)
		}
		l.consumeUntilClosed(q, ch)
		_ = conn.Close()
	}
}

func (l *load) consumeUntilClosed(q *queueLoad, ch *amqp.Channel) {
	if err := ch.Qos(1000, 0, false); err != nil {
		return
	}
	deliveries, err := ch.Consume(q.name, "", false, false, false, false, nil)
	if err != nil {
		time.Sleep(200 * time.Millisecond)
		return
	}
	idle := time.NewTicker(time.Second)
	defer idle.Stop()
	for {
		select {
		case d, ok := <-deliveries:
			if !ok {
				return
			}
			id, _ := strconv.ParseInt(d.MessageId, 10, 64)
			sentAt, _ := d.Headers["sent-at"].(int64)
			q.mu.Lock()
			q.consumed[id]++
			if sentAt > 0 {
				q.endToEnd = append(q.endToEnd, time.Since(time.Unix(0, sentAt)))
			}
			q.mu.Unlock()
			_ = d.Ack(false)
		case <-idle.C:
			if l.ctx.Err() != nil && l.drained() {
				return
			}
		}
	}
}

func (l *load) drained() bool {
	for _, q := range l.queues {
		q.mu.Lock()
		missing := 0
		for id := range q.confirmed {
			if q.consumed[id] == 0 {
				missing++
			}
		}
		q.mu.Unlock()
		if missing > 0 && time.Since(l.stopped) < 30*time.Second {
			return false
		}
	}
	return true
}

func (l *load) Stop() loadStats {
	l.stopped = time.Now()
	l.stop()
	l.wg.Wait()
	elapsed := l.stopped.Sub(l.started).Seconds()
	var s loadStats
	var confirmLatency, endToEnd []time.Duration
	for _, q := range l.queues {
		q.mu.Lock()
		s.Published += q.published
		s.Confirmed += len(q.confirmed)
		s.Nacked += q.nacked
		for _, n := range q.consumed {
			s.Consumed++
			s.Duplicates += n - 1
		}
		for id := range q.confirmed {
			if q.consumed[id] == 0 {
				s.Lost++
			}
		}
		confirmLatency = append(confirmLatency, q.confirmLatency...)
		endToEnd = append(endToEnd, q.endToEnd...)
		s.MaxConfirmGap = max(s.MaxConfirmGap, q.maxGap)
		q.mu.Unlock()
	}
	s.Reconnects = int(l.reconnects.Load())
	s.PublishRate = float64(s.Confirmed) / elapsed
	s.ConsumeRate = float64(s.Consumed) / elapsed
	s.ConfirmP50, s.ConfirmP99 = percentile(confirmLatency, 50), percentile(confirmLatency, 99)
	s.EndToEndP50, s.EndToEndP99 = percentile(endToEnd, 50), percentile(endToEnd, 99)
	return s
}

func (l *load) QueueConfirmGap(queue string) time.Duration {
	for _, q := range l.queues {
		if q.name == queue {
			q.mu.Lock()
			defer q.mu.Unlock()
			return time.Since(q.lastConfirm)
		}
	}
	return 0
}

func (l *load) ConfirmGapSince() time.Duration {
	var last time.Time
	for _, q := range l.queues {
		q.mu.Lock()
		if q.lastConfirm.After(last) {
			last = q.lastConfirm
		}
		q.mu.Unlock()
	}
	if last.IsZero() {
		return time.Since(l.started)
	}
	return time.Since(last)
}

func fixedURLs(urls ...string) func() []string { return func() []string { return urls } }

func percentile(samples []time.Duration, p int) time.Duration {
	if len(samples) == 0 {
		return 0
	}
	slices.Sort(samples)
	return samples[(len(samples)-1)*p/100]
}
