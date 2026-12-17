// SPDX-FileCopyrightText: 2026 Zextras <https://www.zextras.com>
//
// SPDX-License-Identifier: AGPL-3.0-only

package tests

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
)

func TestThreeNodeCluster(t *testing.T) {
	t.Parallel()
	c := startCluster(t, 3)

	t.Run("every node registers in Consul with its Erlang node name", func(t *testing.T) {
		entries := c.ConsulServices(nodePrefix)
		var names []string
		for _, e := range entries {
			names = append(names, e.Service.Meta["erlang-node-name"])
			for _, check := range e.Checks {
				if check.Status != "passing" {
					t.Errorf("%s has a %s check", e.Service.ID, check.Status)
				}
			}
		}
		if !sameSet(names, []string{c.Nodes[0].NodeName(), c.Nodes[1].NodeName(), c.Nodes[2].NodeName()}) {
			t.Errorf("registered nodes %v", names)
		}
	})

	t.Run("every node uses the cookie stored in Consul, readable by its owner only", func(t *testing.T) {
		stored := c.KV(nodePrefix + "/erlang-cookie")
		if len(stored) != 64 {
			t.Fatalf("stored cookie has %d characters", len(stored))
		}
		for _, n := range c.Nodes {
			cookie := strings.TrimSpace(n.Exec("cat", "/var/lib/rabbitmq/.erlang.cookie"))
			mode := strings.TrimSpace(n.Exec("stat", "-c", "%a %U", "/var/lib/rabbitmq/.erlang.cookie"))
			if cookie != stored || mode != "600 rabbitmq" {
				t.Errorf("%s: cookie matches %t, mode %q", n.Name, cookie == stored, mode)
			}
		}
	})

	t.Run("setup-users creates the service users with the credentials in Consul", func(t *testing.T) {
		for _, user := range []struct{ key, tags string }{{"default", "[]"}, {"admin", "[administrator]"}} {
			name := c.KV("carbonio-message-broker/" + user.key + "/username")
			password := c.KV("carbonio-message-broker/" + user.key + "/password")
			eventually(t, time.Minute, name+" exists", func() bool {
				code, _, _ := c.Nodes[1].exec(context.Background(), "rabbitmqctl", "authenticate_user", name, password)
				return code == 0
			})
			if users := c.Nodes[2].Exec("rabbitmqctl", "-q", "list_users"); !strings.Contains(users, name+"\t"+user.tags) {
				t.Errorf("%s has not tags %s:\n%s", name, user.tags, users)
			}
		}
	})

	t.Run("setup-users restores a changed password and keeps the one consumers cached", func(t *testing.T) {
		name := c.KV("carbonio-message-broker/default/username")
		password := c.KV("carbonio-message-broker/default/password")
		c.Nodes[0].Exec("rabbitmqctl", "change_password", name, "drifted")
		c.Nodes[0].Exec("carbonio-message-broker-setup-users")
		if got := c.KV("carbonio-message-broker/default/password"); got != password {
			t.Fatalf("password in Consul changed")
		}
		c.Nodes[0].Exec("rabbitmqctl", "authenticate_user", name, password)
	})

	t.Run("every feature flag is enabled", func(t *testing.T) {
		eventually(t, time.Minute, "feature flags enabled", func() bool {
			_, out, _ := c.Nodes[0].exec(context.Background(), "rabbitmqctl", "-q", "list_feature_flags", "name", "state")
			return strings.Contains(out, "enabled") && !strings.Contains(out, "disabled")
		})
	})

	t.Run("durable queues declared without a type are quorum queues on three nodes", func(t *testing.T) {
		declare(t, c.Nodes[0], "events.untyped", true, false, nil)
		q := mustQueue(t, c.Nodes[1], "events.untyped")
		if q.Type != "quorum" || len(q.Members) != 3 {
			t.Errorf("type %s with %d members", q.Type, len(q.Members))
		}
	})

	t.Run("auto-delete queues declared without a type stay classic", func(t *testing.T) {
		declare(t, c.Nodes[0], "events.autodelete", true, true, nil)
		if q := mustQueue(t, c.Nodes[0], "events.autodelete"); q.Type != "classic" {
			t.Errorf("type %s", q.Type)
		}
	})

	t.Run("transient non-exclusive queues are refused", func(t *testing.T) {
		err := tryDeclare(c.Nodes[0], "events.transient", false, false, nil)
		var amqpErr *amqp.Error
		if !errors.As(err, &amqpErr) || !strings.Contains(amqpErr.Reason, "transient_nonexcl_queues") {
			t.Errorf("declaration error %v", err)
		}
	})

	t.Run("a message published on one node is consumed on another", func(t *testing.T) {
		declare(t, c.Nodes[0], "events.roundtrip", true, false, nil)
		l := startLoad(loadConfig{urls: fixedURLs(c.Nodes[1].AMQPURL(), c.Nodes[2].AMQPURL()), queues: []string{"events.roundtrip"}, rate: 100, size: 256})
		time.Sleep(3 * time.Second)
		if s := l.Stop(); s.Confirmed == 0 || s.Lost != 0 {
			t.Errorf("%s", s)
		}
	})
}

func TestNodesJoinOneAtATime(t *testing.T) {
	t.Parallel()
	c := startCluster(t, 3, sequentially())
	if q := declareAndGet(t, c.Nodes[2], "events.sequential"); len(q.Members) != 3 {
		t.Errorf("%d members", len(q.Members))
	}
}

func TestQuorumQueuesGrowOntoNodesThatJoinLater(t *testing.T) {
	t.Parallel()
	c := startCluster(t, 1)
	if q := declareAndGet(t, c.Nodes[0], "events.early"); len(q.Members) != 1 {
		t.Fatalf("%d members on a single node", len(q.Members))
	}
	c.AddNode(3 * time.Minute)
	c.AddNode(3 * time.Minute)
	took := eventually(t, 2*time.Minute, "queue grows to 3 members", func() bool {
		q, err := c.Nodes[0].Queue("events.early")
		return err == nil && len(q.Online) == 3
	})
	t.Logf("queue reached 3 members %s after the third node booted", took.Round(time.Second))
}

func TestClusterKeepsServingWhenANodeDies(t *testing.T) {
	t.Parallel()
	c := startCluster(t, 3)
	l := startLoad(loadConfig{urls: c.LiveURLs, queues: []string{"events.failover"}, rate: 200, size: 512})
	time.Sleep(3 * time.Second)

	leader := c.NodeByName(mustQueue(t, c.Nodes[0], "events.failover").Leader)
	survivor := otherThan(c, leader)
	leader.Kill()
	election := eventually(t, 30*time.Second, "a new leader", func() bool {
		q, err := survivor.Queue("events.failover")
		return err == nil && q.Leader != "" && q.Leader != leader.NodeName()
	})
	eventually(t, 30*time.Second, "publishing resumes", func() bool { return l.ConfirmGapSince() < time.Second })

	leader.Start()
	rejoin := eventually(t, 3*time.Minute, "the killed node rejoins", func() bool {
		q, err := survivor.Queue("events.failover")
		return err == nil && len(q.Online) == 3
	})
	s := l.Stop()
	t.Logf("leader elected in %s, node back in %s; %s", election.Round(100*time.Millisecond), rejoin.Round(time.Second), s)
	if s.Lost != 0 {
		t.Errorf("%d confirmed messages lost", s.Lost)
	}
}

func TestLosingTheMajorityBlocksPublishingUntilANodeReturns(t *testing.T) {
	t.Parallel()
	c := startCluster(t, 3)
	l := startLoad(loadConfig{urls: fixedURLs(c.Nodes[0].AMQPURL()), queues: []string{"events.majority"}, rate: 100, size: 256})
	time.Sleep(3 * time.Second)

	c.Nodes[1].Stop()
	c.Nodes[2].Stop()
	time.Sleep(15 * time.Second)
	if gap := l.ConfirmGapSince(); gap < 10*time.Second {
		t.Errorf("publishes were still confirmed %s ago without a majority", gap)
	}

	c.Nodes[1].Start()
	recovery := eventually(t, 3*time.Minute, "publishing resumes", func() bool { return l.ConfirmGapSince() < time.Second })
	s := l.Stop()
	t.Logf("publishing resumed %s after a second node started; %s", recovery.Round(time.Second), s)
	if s.Lost != 0 {
		t.Errorf("%d confirmed messages lost", s.Lost)
	}
}

func TestRestartedNodesWaitForAMajorityToBoot(t *testing.T) {
	t.Parallel()
	c := startCluster(t, 3)
	for _, n := range c.Nodes {
		n.Stop()
	}

	c.Nodes[0].Start()
	time.Sleep(30 * time.Second)
	if c.Nodes[0].IsRunning(context.Background()) {
		t.Fatalf("%s booted alone although it was a member of a 3-node cluster", c.Nodes[0].Name)
	}

	c.Nodes[1].Start()
	took := eventually(t, 3*time.Minute, "two nodes boot", func() bool {
		return c.Nodes[0].IsRunning(context.Background()) && c.Nodes[1].IsRunning(context.Background())
	})
	c.Nodes[2].Start()
	c.Nodes[2].awaitRunning(context.Background(), 3*time.Minute)
	t.Logf("first two nodes booted %s after the second one started", took.Round(time.Second))
}

func TestLeavingNodeHandsOverItsReplicasAndCanRejoin(t *testing.T) {
	t.Parallel()
	c := startCluster(t, 3)
	declare(t, c.Nodes[0], "events.handover", true, false, nil)

	c.Nodes[2].Leave()
	status, err := c.Nodes[0].ClusterStatus()
	if err != nil || len(status.DiskNodes) != 2 {
		t.Fatalf("cluster after leave: %+v %v", status, err)
	}
	eventually(t, 30*time.Second, "the queue keeps 2 members", func() bool {
		q, err := c.Nodes[0].Queue("events.handover")
		return err == nil && len(q.Members) == 2
	})

	c.Nodes[2].Exec("rabbitmqctl", "start_app")
	took := eventually(t, 2*time.Minute, "the node rejoins and the queue grows back", func() bool {
		q, err := c.Nodes[0].Queue("events.handover")
		return err == nil && len(q.Online) == 3
	})
	t.Logf("rejoined with 3 replicas in %s", took.Round(time.Second))
}

func TestBrokerExitsWhenItCannotReadTheClusterCookie(t *testing.T) {
	t.Parallel()
	c := startConsul(t, brokerImage(t))
	mustExec(t, c.consul, "consul", "acl", "policy", "create", "-name", "no-kv", "-rules", `node_prefix "" { policy = "read" }`)
	var token struct{ SecretID string }
	if err := json.Unmarshal([]byte(mustExec(t, c.consul, "consul", "acl", "token", "create", "-policy-name", "no-kv", "-format", "json")), &token); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	ctr, err := testcontainers.Run(ctx, c.image,
		testcontainers.WithEnv(map[string]string{"CONSUL_SETUP": "true", "CONSUL_HTTP_ADDR": "http://consul:8500", "CONSUL_HTTP_TOKEN": token.SecretID}),
		network.WithNetwork([]string{"rmq-denied." + domain}, c.network),
		testcontainers.WithFiles(testcontainers.ContainerFile{Reader: strings.NewReader(token.SecretID), ContainerFilePath: tokenPath, FileMode: 0o600}),
		testcontainers.WithWaitStrategy(wait.ForExit().WithExitTimeout(time.Minute)),
	)
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Fatal(err)
	}
	state, err := ctr.State(ctx)
	if err != nil || state.ExitCode != 1 {
		t.Fatalf("exit code %d, %v", state.ExitCode, err)
	}
	logs, err := ctr.Logs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := io.ReadAll(logs)
	if !strings.Contains(string(out), "Cannot read the Erlang cookie from Consul KV") {
		t.Errorf("logs:\n%s", out)
	}
}

func TestPackageConfigurationBootsOnTheShippedRabbitMQ(t *testing.T) {
	t.Parallel()
	c := startCluster(t, 1)
	conf, err := os.ReadFile(filepath.Join("..", "package", "rabbitmq.conf"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ctr, err := testcontainers.Run(ctx, c.image,
		testcontainers.WithEnv(map[string]string{"CONSUL_ACL_TOKEN": c.brokerToken, "RABBITMQ_NODENAME": nodePrefix, "RABBITMQ_USE_LONGNAME": "true"}),
		testcontainers.WithConfigModifier(func(cfg *container.Config) { cfg.Hostname, cfg.Domainname = "vm-1", domain }),
		network.WithNetwork([]string{"vm-1." + domain}, c.network),
		testcontainers.WithFiles(
			testcontainers.ContainerFile{Reader: strings.NewReader(string(conf) + "\ncluster_formation.consul.host = consul\n"), ContainerFilePath: "/etc/rabbitmq/conf.d/90-package.conf", FileMode: 0o644},
			testcontainers.ContainerFile{HostFilePath: filepath.Join("..", "package", "default_schema.json"), ContainerFilePath: "/etc/carbonio/message-broker/default_schema.json", FileMode: 0o644},
			testcontainers.ContainerFile{Reader: strings.NewReader(c.KV(nodePrefix + "/erlang-cookie")), ContainerFilePath: "/var/lib/rabbitmq/.erlang.cookie", FileMode: 0o600},
		),
		testcontainers.WithWaitStrategy(wait.ForExec([]string{"rabbitmq-diagnostics", "-q", "check_running"}).WithStartupTimeout(3*time.Minute)),
	)
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Fatal(err)
	}
	environment := mustExec(t, ctr, "rabbitmqctl", "-q", "environment")
	for _, setting := range []string{"{default_queue_type,rabbit_quorum_queue}", "{discovery_retry_limit,unlimited}", `{consul_lock_prefix,"carbonio-message-broker-clustered"}`} {
		if !strings.Contains(strings.Join(strings.Fields(environment), ""), setting) {
			t.Errorf("environment lacks %s", setting)
		}
	}
	status := mustExec(t, ctr, "rabbitmqctl", "cluster_status", "--formatter", "json")
	if !strings.Contains(status, c.Nodes[0].NodeName()) {
		t.Errorf("the VM-configured node did not join the cluster: %s", status)
	}
}

func declare(t testing.TB, n *Node, queue string, durable, autoDelete bool, args amqp.Table) {
	t.Helper()
	if err := tryDeclare(n, queue, durable, autoDelete, args); err != nil {
		t.Fatalf("declare %s: %v", queue, err)
	}
}

func tryDeclare(n *Node, queue string, durable, autoDelete bool, args amqp.Table) error {
	conn, err := amqp.Dial(n.AMQPURL())
	if err != nil {
		return err
	}
	defer conn.Close()
	ch, err := conn.Channel()
	if err != nil {
		return err
	}
	_, err = ch.QueueDeclare(queue, durable, autoDelete, false, false, args)
	return err
}

func declareAndGet(t testing.TB, n *Node, queue string) QueueInfo {
	t.Helper()
	declare(t, n, queue, true, false, nil)
	return mustQueue(t, n, queue)
}

func mustQueue(t testing.TB, n *Node, queue string) QueueInfo {
	t.Helper()
	var q QueueInfo
	eventually(t, 30*time.Second, queue+" visible", func() bool {
		var err error
		q, err = n.Queue(queue)
		return err == nil && (q.Type != "quorum" || q.Leader != "")
	})
	return q
}

func otherThan(c *Cluster, excluded *Node) *Node {
	for _, n := range c.Nodes {
		if n != excluded {
			return n
		}
	}
	return nil
}
