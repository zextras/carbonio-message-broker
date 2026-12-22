// SPDX-FileCopyrightText: 2026 Zextras <https://www.zextras.com>
//
// SPDX-License-Identifier: AGPL-3.0-only

package tests

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

// The RabbitMQ of the last released image: move it forward with docker/Dockerfile after each release.
const previousRabbitMQ = "docker.io/library/rabbitmq:4.2.5-management-alpine"

var previous = struct {
	once sync.Once
	tag  string
	err  error
}{}

func previousImage(t testing.TB) string {
	t.Helper()
	previous.once.Do(func() {
		previous.tag, previous.err = buildBrokerImage(context.Background(), "carbonio-message-broker:test-previous", previousRabbitMQ)
	})
	if previous.err != nil {
		t.Fatalf("build previous broker image: %v", previous.err)
	}
	return previous.tag
}

func TestRollingUpgradeFromThePreviousReleaseKeepsServing(t *testing.T) {
	t.Parallel()
	c := startCluster(t, 3, withImage(previousImage(t)))
	current := brokerImage(t)
	before := strings.TrimSpace(c.Nodes[0].Exec("rabbitmqctl", "-q", "version"))
	l := startLoad(loadConfig{urls: c.LiveURLs, queues: []string{"events.upgrade"}, rate: 200, size: 512})
	time.Sleep(3 * time.Second)

	for _, n := range c.Nodes {
		n.Exec("rabbitmq-upgrade", "await_online_quorum_plus_one", "--timeout", "120")
		n.Exec("rabbitmq-upgrade", "drain")
		start := time.Now()
		n.Replace(current)
		n.awaitRunning(context.Background(), 3*time.Minute)
		t.Logf("%s upgraded and running in %s", n.Name, time.Since(start).Round(time.Second))
	}
	eventually(t, 2*time.Minute, "every replica back online", func() bool {
		q, err := c.Nodes[0].Queue("events.upgrade")
		return err == nil && len(q.Online) == 3
	})
	s := l.Stop()
	t.Logf("%s -> %s: %s", before, strings.TrimSpace(c.Nodes[0].Exec("rabbitmqctl", "-q", "version")), s)
	if s.Lost != 0 {
		t.Errorf("%d confirmed messages lost", s.Lost)
	}

	c.Nodes[0].Exec("rabbitmqctl", "enable_feature_flag", "all")
	if flags := c.Nodes[2].Exec("rabbitmqctl", "-q", "list_feature_flags", "name", "state"); strings.Contains(flags, "disabled") {
		t.Errorf("feature flags still disabled after the upgrade:\n%s", flags)
	}
}

func TestComposeVolumeUpgradesInPlaceFromThePreviousRelease(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	volume := fmt.Sprintf("broker-test-standalone-%d", time.Now().UnixNano())
	run := func(image string, opts ...testcontainers.TerminateOption) *testcontainers.DockerContainer {
		ctr, err := testcontainers.Run(ctx, image,
			testcontainers.WithConfigModifier(func(cfg *container.Config) { cfg.Hostname = "broker" }),
			testcontainers.WithMounts(testcontainers.VolumeMount(volume, "/var/lib/rabbitmq")),
			testcontainers.WithExposedPorts(amqpPort),
			testcontainers.WithWaitStrategy(wait.ForLog("Server startup complete").WithStartupTimeout(3*time.Minute)),
		)
		testcontainers.CleanupContainer(t, ctr, opts...)
		if err != nil {
			t.Fatalf("start %s: %v", image, err)
		}
		return ctr
	}

	old := run(previousImage(t))
	mustExec(t, old, "rabbitmqctl", "add_user", testUser, testPassword)
	mustExec(t, old, "rabbitmqctl", "set_permissions", "-p", "/", testUser, ".*", ".*", ".*")
	publishPersistent(t, old, "events.kept", 100)
	timeout := time.Minute
	if err := old.Stop(ctx, &timeout); err != nil {
		t.Fatal(err)
	}
	if err := old.Terminate(ctx); err != nil {
		t.Fatal(err)
	}

	current := run(brokerImage(t), testcontainers.RemoveVolumes(volume))
	if version := strings.TrimSpace(mustExec(t, current, "rabbitmqctl", "-q", "version")); !strings.HasPrefix(version, "4.4.") {
		t.Errorf("running %s", version)
	}
	if queues := mustExec(t, current, "rabbitmqctl", "-q", "list_queues", "name", "messages"); !strings.Contains(queues, "events.kept\t100") {
		t.Errorf("queues after the upgrade:\n%s", queues)
	}
}

func publishPersistent(t testing.TB, ctr *testcontainers.DockerContainer, queue string, count int) {
	t.Helper()
	ctx := context.Background()
	host, _ := ctr.Host(ctx)
	port, err := ctr.MappedPort(ctx, amqpPort)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := amqp.Dial(fmt.Sprintf("amqp://%s:%s@%s:%s/", testUser, testPassword, host, port.Port()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ch, err := conn.Channel()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ch.QueueDeclare(queue, true, false, false, false, nil); err != nil {
		t.Fatal(err)
	}
	if err := ch.Confirm(false); err != nil {
		t.Fatal(err)
	}
	for i := range count {
		confirm, err := ch.PublishWithDeferredConfirmWithContext(ctx, "", queue, false, false, amqp.Publishing{DeliveryMode: amqp.Persistent, Body: []byte(fmt.Sprint(i))})
		if err != nil || !confirm.Wait() {
			t.Fatalf("publish %d: %v", i, err)
		}
	}
}
