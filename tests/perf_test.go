// SPDX-FileCopyrightText: 2026 Zextras <https://www.zextras.com>
//
// SPDX-License-Identifier: AGPL-3.0-only

package tests

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

const perfStep = 20 * time.Second

func requirePerf(t *testing.T) {
	if os.Getenv("BROKER_PERF") == "" {
		t.Skip("set BROKER_PERF=1 to measure performance")
	}
}

func TestPerfThroughput(t *testing.T) {
	requirePerf(t)
	rates := []int{1000, 2000, 5000, 10000, 20000, 0}
	for _, topology := range []struct {
		nodes     int
		queueType string
	}{{1, "classic"}, {1, "quorum"}, {3, "quorum"}, {5, "quorum"}} {
		t.Run(fmt.Sprintf("%d nodes %s", topology.nodes, topology.queueType), func(t *testing.T) {
			start := time.Now()
			c := startCluster(t, topology.nodes)
			t.Logf("cluster formed in %s", time.Since(start).Round(time.Second))
			for i, rate := range rates {
				queues := make([]string, 4)
				for q := range queues {
					queues[q] = fmt.Sprintf("perf.%d.%d", i, q)
				}
				l := startLoad(loadConfig{urls: c.LiveURLs, queues: queues, queueType: topology.queueType, rate: rate, size: 1024})
				time.Sleep(perfStep)
				s := l.Stop()
				t.Logf("PERF throughput | %d | %s | %s | %.0f | %s | %s | %s | %s | %d |", topology.nodes, topology.queueType, rateLabel(rate),
					s.PublishRate, ms(s.ConfirmP50), ms(s.ConfirmP99), ms(s.EndToEndP50), ms(s.EndToEndP99), s.Lost)
				for _, q := range queues {
					c.Nodes[0].Exec("rabbitmqctl", "-q", "delete_queue", q)
				}
			}
		})
	}
}

func TestPerfFailover(t *testing.T) {
	requirePerf(t)
	for _, size := range []int{3, 5} {
		for _, fault := range []string{"kill", "freeze"} {
			t.Run(fmt.Sprintf("%d nodes %s leader", size, fault), func(t *testing.T) {
				c := startCluster(t, size)
				declare(t, c.Nodes[0], "perf.failover", true, false, nil)
				leader := c.NodeByName(mustQueue(t, c.Nodes[0], "perf.failover").Leader)
				var clients []string
				for _, n := range c.Nodes {
					if n != leader {
						clients = append(clients, n.AMQPURL())
					}
				}
				survivor := otherThan(c, leader)
				l := startLoad(loadConfig{urls: fixedURLs(clients...), queues: []string{"perf.failover"}, rate: 1000, size: 1024})
				time.Sleep(5 * time.Second)

				faultAt := time.Now()
				var newLeader time.Duration
				if fault == "kill" {
					leader.Kill()
					// a frozen node stalls the management API of its peers, so only the kill is timed there
					newLeader = eventually(t, time.Minute, "a new leader in the management API", func() bool {
						q, err := survivor.Queue("perf.failover")
						return err == nil && q.Leader != "" && q.Leader != leader.NodeName()
					})
				} else {
					leader.Freeze()
				}
				eventually(t, 3*time.Minute, "publishing resumes", func() bool {
					return time.Since(faultAt) > 2*time.Second && l.ConfirmGapSince() < 200*time.Millisecond
				})
				time.Sleep(30 * time.Second)

				recoverAt := time.Now()
				if fault == "kill" {
					leader.Start()
					leader.awaitRunning(t.Context(), 3*time.Minute)
				} else {
					leader.Thaw()
				}
				booted := time.Since(recoverAt)
				caughtUp := eventually(t, 3*time.Minute, "every replica online", func() bool {
					q, err := survivor.Queue("perf.failover")
					return err == nil && len(q.Online) == len(q.Members)
				})
				s := l.Stop()
				t.Logf("PERF failover | %d | %s | %s | %s | %s | %s | %d | %d |", size, fault, ms(s.MaxConfirmGap), ms(newLeader), ms(booted), ms(caughtUp), s.Lost, s.Duplicates)
			})
		}
	}
}

func TestPerfScaleDown(t *testing.T) {
	requirePerf(t)
	t.Run("graceful 5 to 3 to 1", func(t *testing.T) {
		c := startCluster(t, 5)
		queues := []string{"perf.scale.a", "perf.scale.b"}
		l := startLoad(loadConfig{urls: c.LiveURLs, queues: queues, rate: 1000, size: 1024})
		time.Sleep(5 * time.Second)
		t.Logf("5 nodes: %s", members(c, queues))
		for _, n := range []*Node{c.Nodes[4], c.Nodes[3], c.Nodes[2], c.Nodes[1]} {
			start := time.Now()
			n.Leave()
			n.Stop()
			status, _ := c.Nodes[0].ClusterStatus()
			time.Sleep(10 * time.Second)
			t.Logf("PERF scale-down | %s left in %s | %d nodes | %s | last confirm %s ago |", n.Name, ms(time.Since(start)-10*time.Second), len(status.RunningNodes), members(c, queues), ms(l.ConfirmGapSince()))
			if l.ConfirmGapSince() > time.Second {
				t.Errorf("publishing stalled with %d nodes", len(status.RunningNodes))
			}
		}
		s := l.Stop()
		t.Logf("PERF scale-down graceful | %s", s)
		if s.Lost != 0 {
			t.Errorf("%d confirmed messages lost", s.Lost)
		}
	})

	t.Run("abrupt loss of 2 of 5, both replicas of one queue", func(t *testing.T) {
		c := startCluster(t, 5)
		queues := []string{"perf.abrupt.a", "perf.abrupt.b"}
		l := startLoad(loadConfig{urls: fixedURLs(c.Nodes[0].AMQPURL()), queues: queues, rate: 1000, size: 1024})
		time.Sleep(5 * time.Second)
		a := mustQueue(t, c.Nodes[0], "perf.abrupt.a")
		b := mustQueue(t, c.Nodes[0], "perf.abrupt.b")
		var lost []*Node
		for _, member := range a.Members {
			if n := c.NodeByName(member); n != c.Nodes[0] && len(lost) < 2 {
				lost = append(lost, n)
			}
		}
		for _, n := range lost {
			n.Kill()
		}
		time.Sleep(20 * time.Second)
		bLost := 0
		for _, n := range lost {
			if slices.Contains(b.Members, n.NodeName()) {
				bLost++
			}
		}
		code, _, _ := c.Nodes[0].exec(t.Context(), "rabbitmqctl", "-q", "list_queues", "name")
		t.Logf("PERF scale-down abrupt | killed %s and %s | queue a lost 2 of 3 replicas: last confirm %s ago | queue b lost %d of 3: last confirm %s ago | metadata reads exit %d |",
			lost[0].Name, lost[1].Name, ms(l.QueueConfirmGap("perf.abrupt.a")), bLost, ms(l.QueueConfirmGap("perf.abrupt.b")), code)
		if declareErr := tryDeclare(c.Nodes[0], "perf.abrupt.new", true, false, nil); declareErr != nil {
			t.Errorf("declaring a queue with 3 of 5 nodes up: %v", declareErr)
		}
		_, out, _ := c.Nodes[0].exec(t.Context(), "rabbitmqctl", "forget_cluster_node", lost[0].NodeName())
		t.Logf("forget_cluster_node %s: %s", lost[0].Name, strings.TrimSpace(out))

		lost[1].Start()
		resumed := eventually(t, 3*time.Minute, "queue a resumes", func() bool { return l.QueueConfirmGap("perf.abrupt.a") < 200*time.Millisecond })
		s := l.Stop()
		t.Logf("PERF scale-down abrupt | queue a resumed %s after one of its nodes restarted | %s", ms(resumed), s)
		if s.Lost != 0 {
			t.Errorf("%d confirmed messages lost", s.Lost)
		}
	})
}

func members(c *Cluster, queues []string) string {
	var out []string
	for _, name := range queues {
		q, err := c.Nodes[0].Queue(name)
		if err != nil {
			out = append(out, name+": "+err.Error())
			continue
		}
		out = append(out, fmt.Sprintf("%s %d/%d online", name, len(q.Online), len(q.Members)))
	}
	return strings.Join(out, ", ")
}

func rateLabel(rate int) string {
	if rate == 0 {
		return "max"
	}
	return fmt.Sprint(rate)
}

func ms(d time.Duration) string {
	if d >= 10*time.Second {
		return d.Round(time.Second).String()
	}
	if d >= time.Second {
		return d.Round(100 * time.Millisecond).String()
	}
	return d.Round(100 * time.Microsecond).String()
}
