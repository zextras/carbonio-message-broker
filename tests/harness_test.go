// SPDX-FileCopyrightText: 2026 Zextras <https://www.zextras.com>
//
// SPDX-License-Identifier: AGPL-3.0-only

package tests

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/testcontainers/testcontainers-go"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
)

const (
	consulImage     = "docker.io/hashicorp/consul:1.22"
	managementToken = "root"
	nodePrefix      = "carbonio-message-broker-clustered"
	domain          = "broker.test"
	tokenPath       = "/etc/carbonio/message-broker/service-discover/token"
	testUser        = "tester"
	testPassword    = "tester"
	amqpPort        = "10000/tcp"
	managementPort  = "10001/tcp"
)

// Bounds the brokers running at once, so parallel tests fit a laptop or a CI agent and keep their timings.
var clusterSlots = make(chan struct{}, 4)

var currentImage = struct {
	once sync.Once
	tag  string
	err  error
}{}

func brokerImage(t testing.TB) string {
	t.Helper()
	currentImage.once.Do(func() {
		currentImage.tag, currentImage.err = buildBrokerImage(context.Background(), "carbonio-message-broker:test", "")
	})
	if currentImage.err != nil {
		t.Fatalf("build broker image: %v", currentImage.err)
	}
	return currentImage.tag
}

func buildBrokerImage(ctx context.Context, tag, rabbitmqBase string) (string, error) {
	root, err := filepath.Abs("..")
	if err != nil {
		return "", err
	}
	dockerfile, err := os.ReadFile(filepath.Join(root, "docker", "Dockerfile"))
	if err != nil {
		return "", err
	}
	// testcontainers drives the classic builder: the host is the platform, and the scripts are 755 in git.
	for _, buildKitOnly := range []string{"--platform=$TARGETPLATFORM ", "--chmod=755 "} {
		dockerfile = bytes.ReplaceAll(dockerfile, []byte(buildKitOnly), nil)
	}
	if rabbitmqBase != "" {
		dockerfile = regexp.MustCompile(`(?m)^FROM docker\.io/library/rabbitmq:\S+`).ReplaceAll(dockerfile, []byte("FROM "+rabbitmqBase))
	}
	buildContext, err := tarBuildContext(root, dockerfile, "docker", "package")
	if err != nil {
		return "", err
	}
	repo, version, _ := strings.Cut(tag, ":")
	provider, err := testcontainers.NewDockerProvider()
	if err != nil {
		return "", err
	}
	defer provider.Close()
	return provider.BuildImage(ctx, &testcontainers.ContainerRequest{FromDockerfile: testcontainers.FromDockerfile{
		ContextArchive: buildContext,
		Dockerfile:     "Dockerfile",
		Repo:           repo,
		Tag:            version,
		KeepImage:      true,
	}})
}

func tarBuildContext(root string, dockerfile []byte, dirs ...string) (io.ReadSeeker, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	add := func(name string, mode int64, content []byte) error {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(content))}); err != nil {
			return err
		}
		_, err := tw.Write(content)
		return err
	}
	if err := add("Dockerfile", 0o644, dockerfile); err != nil {
		return nil, err
	}
	for _, dir := range dirs {
		err := filepath.Walk(filepath.Join(root, dir), func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				return err
			}
			content, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			return add(filepath.ToSlash(rel), int64(info.Mode().Perm()), content)
		})
		if err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return bytes.NewReader(buf.Bytes()), nil
}

type Cluster struct {
	t           testing.TB
	image       string
	network     *testcontainers.DockerNetwork
	consul      *testcontainers.DockerContainer
	brokerToken string
	docker      *testcontainers.DockerClient
	Nodes       []*Node
}

type Node struct {
	cluster   *Cluster
	Name      string
	container *testcontainers.DockerContainer
	volume    string
	image     string
}

func (n *Node) Host() string     { return n.Name + "." + domain }
func (n *Node) NodeName() string { return nodePrefix + "@" + n.Host() }

type clusterOption func(*clusterConfig)

type clusterConfig struct {
	image      string
	sequential bool
}

func withImage(image string) clusterOption { return func(c *clusterConfig) { c.image = image } }

func sequentially() clusterOption { return func(c *clusterConfig) { c.sequential = true } }

func startCluster(t testing.TB, size int, opts ...clusterOption) *Cluster {
	t.Helper()
	cfg := clusterConfig{}
	for _, opt := range opts {
		opt(&cfg)
	}
	if cfg.image == "" {
		cfg.image = brokerImage(t)
	}
	ctx := context.Background()
	c := startConsul(t, cfg.image)

	nodes := make([]*Node, size)
	for i := range nodes {
		nodes[i] = c.newNode(fmt.Sprintf("rmq-%d", i+1))
	}
	if cfg.sequential {
		for _, n := range nodes {
			n.create(ctx)
			n.awaitRunning(ctx, 3*time.Minute)
		}
	} else {
		var wg sync.WaitGroup
		for _, n := range nodes {
			wg.Go(func() { n.create(ctx) })
		}
		wg.Wait()
		for _, n := range nodes {
			n.awaitRunning(ctx, 3*time.Minute)
		}
	}
	c.Nodes = nodes
	c.awaitMembers(nodes, 2*time.Minute)
	c.addTestUser()
	return c
}

func startConsul(t testing.TB, image string) *Cluster {
	t.Helper()
	clusterSlots <- struct{}{}
	t.Cleanup(func() { <-clusterSlots })
	ctx := context.Background()
	nw, err := network.New(ctx)
	if err != nil {
		t.Fatalf("create network: %v", err)
	}
	testcontainers.CleanupNetwork(t, nw)
	docker, err := testcontainers.NewDockerClientWithOpts(ctx)
	if err != nil {
		t.Fatalf("docker client: %v", err)
	}
	t.Cleanup(func() { _ = docker.Close() })

	c := &Cluster{t: t, image: image, network: nw, docker: docker}
	policies, err := os.ReadFile(filepath.Join("..", "package", "policies.json"))
	if err != nil {
		t.Fatalf("read policies: %v", err)
	}
	consul, err := testcontainers.Run(ctx, consulImage,
		testcontainers.WithCmd("agent", "-dev", "-client=0.0.0.0",
			"-hcl", `acl { enabled = true default_policy = "deny" tokens { initial_management = "`+managementToken+`" } }`),
		testcontainers.WithEnv(map[string]string{"CONSUL_HTTP_TOKEN": managementToken}),
		testcontainers.WithFiles(testcontainers.ContainerFile{Reader: bytes.NewReader(policies), ContainerFilePath: "/policies.json", FileMode: 0o644}),
		network.WithNetwork([]string{"consul"}, c.network),
		testcontainers.WithWaitStrategy(wait.ForExec([]string{"consul", "members"}).WithStartupTimeout(time.Minute)),
	)
	testcontainers.CleanupContainer(t, consul)
	if err != nil {
		t.Fatalf("start consul: %v", err)
	}
	c.consul = consul
	mustExec(t, consul, "consul", "acl", "policy", "create", "-name", "carbonio-message-broker-policy", "-rules", "@/policies.json")
	var token struct{ SecretID string }
	if err := json.Unmarshal([]byte(mustExec(t, consul, "consul", "acl", "token", "create", "-policy-name", "carbonio-message-broker-policy", "-format", "json")), &token); err != nil {
		t.Fatalf("parse broker token: %v", err)
	}
	c.brokerToken = token.SecretID
	return c
}

func (c *Cluster) newNode(name string) *Node {
	return &Node{cluster: c, Name: name, image: c.image, volume: fmt.Sprintf("broker-test-%s-%s", c.network.ID[:12], name)}
}

func (c *Cluster) AddNode(timeout time.Duration) *Node {
	ctx := context.Background()
	n := c.newNode(fmt.Sprintf("rmq-%d", len(c.Nodes)+1))
	n.create(ctx)
	n.awaitRunning(ctx, timeout)
	c.Nodes = append(c.Nodes, n)
	return n
}

func (n *Node) create(ctx context.Context) {
	t, c := n.cluster.t, n.cluster
	opts := []testcontainers.ContainerCustomizer{
		testcontainers.WithEnv(map[string]string{
			"CONSUL_SETUP":          "true",
			"RABBITMQ_NODENAME":     nodePrefix,
			"RABBITMQ_USE_LONGNAME": "true",
			"CONSUL_HTTP_ADDR":      "http://consul:8500",
			"CONSUL_HTTP_TOKEN":     c.brokerToken,
		}),
		testcontainers.WithConfigModifier(func(cfg *container.Config) {
			cfg.Hostname = n.Name
			cfg.Domainname = domain
		}),
		network.WithNetwork([]string{n.Host()}, c.network),
		testcontainers.WithMounts(testcontainers.VolumeMount(n.volume, "/var/lib/rabbitmq")),
		testcontainers.WithFiles(
			testcontainers.ContainerFile{Reader: strings.NewReader(c.brokerToken), ContainerFilePath: tokenPath, FileMode: 0o600},
			// Each VM and pod has its own Consul agent on 127.0.0.1: here every broker shares the test server.
			testcontainers.ContainerFile{Reader: strings.NewReader("cluster_formation.consul.host = consul\n"), ContainerFilePath: "/etc/rabbitmq/conf.d/30-test-consul.conf", FileMode: 0o644},
		),
		testcontainers.WithExposedPorts(amqpPort, managementPort),
		testcontainers.WithWaitStrategy(wait.ForLog("Waiting for consul agent")),
	}
	ctr, err := testcontainers.Run(ctx, n.image, opts...)
	testcontainers.CleanupContainer(t, ctr, testcontainers.RemoveVolumes(n.volume))
	if err != nil {
		t.Fatalf("start %s: %v", n.Name, err)
	}
	n.container = ctr
}

func (n *Node) awaitRunning(ctx context.Context, timeout time.Duration) {
	n.cluster.t.Helper()
	if err := n.waitRunning(ctx, timeout); err != nil {
		n.cluster.t.Fatalf("%s did not boot in %s: %v\n%s", n.Name, timeout, err, n.logTail(ctx, 40))
	}
}

func (n *Node) waitRunning(ctx context.Context, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		code, _, err := n.exec(ctx, "rabbitmq-diagnostics", "-q", "check_running")
		if err == nil && code == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("check_running exit %d: %v", code, err)
		}
		time.Sleep(time.Second)
	}
}

func (n *Node) IsRunning(ctx context.Context) bool {
	code, _, err := n.exec(ctx, "rabbitmq-diagnostics", "-q", "check_running")
	return err == nil && code == 0
}

func (n *Node) exec(ctx context.Context, cmd ...string) (int, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	code, reader, err := n.container.Exec(ctx, cmd, tcexec.Multiplexed())
	if err != nil {
		return code, "", err
	}
	out, _ := io.ReadAll(reader)
	return code, string(out), nil
}

func (n *Node) Exec(cmd ...string) string {
	n.cluster.t.Helper()
	return mustExec(n.cluster.t, n.container, cmd...)
}

func mustExec(t testing.TB, ctr *testcontainers.DockerContainer, cmd ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	code, reader, err := ctr.Exec(ctx, cmd, tcexec.Multiplexed())
	if err != nil {
		t.Fatalf("%v: %v", cmd, err)
	}
	out, _ := io.ReadAll(reader)
	if code != 0 {
		t.Fatalf("%v exited %d: %s", cmd, code, out)
	}
	return string(out)
}

func (n *Node) logTail(ctx context.Context, lines int) string {
	rc, err := n.container.Logs(ctx)
	if err != nil {
		return ""
	}
	defer rc.Close()
	all, _ := io.ReadAll(rc)
	split := strings.Split(strings.TrimSpace(string(all)), "\n")
	if len(split) > lines {
		split = split[len(split)-lines:]
	}
	return strings.Join(split, "\n")
}

func (n *Node) Stop() {
	timeout := 60 * time.Second
	if err := n.container.Stop(context.Background(), &timeout); err != nil {
		n.cluster.t.Fatalf("stop %s: %v", n.Name, err)
	}
}

func (n *Node) Kill() {
	if _, err := n.cluster.docker.ContainerKill(context.Background(), n.container.GetContainerID(), client.ContainerKillOptions{Signal: "KILL"}); err != nil {
		n.cluster.t.Fatalf("kill %s: %v", n.Name, err)
	}
}

// Freeze pauses every process of the node with its sockets open, like a hung VM.
func (n *Node) Freeze() {
	if _, err := n.cluster.docker.ContainerPause(context.Background(), n.container.GetContainerID(), client.ContainerPauseOptions{}); err != nil {
		n.cluster.t.Fatalf("pause %s: %v", n.Name, err)
	}
}

func (n *Node) Thaw() {
	if _, err := n.cluster.docker.ContainerUnpause(context.Background(), n.container.GetContainerID(), client.ContainerUnpauseOptions{}); err != nil {
		n.cluster.t.Fatalf("unpause %s: %v", n.Name, err)
	}
}

func (n *Node) Start() {
	if err := n.container.Start(context.Background()); err != nil {
		n.cluster.t.Fatalf("start %s: %v", n.Name, err)
	}
}

// Replace recreates the node from another image on the same volume, as a package upgrade does.
func (n *Node) Replace(image string) {
	ctx := context.Background()
	n.Stop()
	if err := n.container.Terminate(ctx); err != nil {
		n.cluster.t.Fatalf("remove %s: %v", n.Name, err)
	}
	n.image = image
	n.create(ctx)
}

// Leave must match the prerm of package/PKGBUILD.
func (n *Node) Leave() {
	n.Exec("rabbitmq-queues", "shrink", n.NodeName())
	n.Exec("rabbitmqctl", "stop_app")
	n.Exec("rabbitmqctl", "reset")
}

func (n *Node) AMQPURL() string {
	u, err := n.amqpURL()
	if err != nil {
		n.cluster.t.Fatalf("amqp url of %s: %v", n.Name, err)
	}
	return u
}

func (n *Node) amqpURL() (string, error) {
	ctx := context.Background()
	host, err := n.container.Host(ctx)
	if err != nil {
		return "", err
	}
	port, err := n.container.MappedPort(ctx, amqpPort)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("amqp://%s:%s@%s:%s/", testUser, testPassword, host, port.Port()), nil
}

func (n *Node) managementURL(path string) (string, error) {
	ctx := context.Background()
	host, err := n.container.Host(ctx)
	if err != nil {
		return "", err
	}
	port, err := n.container.MappedPort(ctx, managementPort)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("http://%s:%s/api/%s", host, port.Port(), path), nil
}

type QueueInfo struct {
	Name     string   `json:"name"`
	Type     string   `json:"type"`
	Leader   string   `json:"leader"`
	Members  []string `json:"members"`
	Online   []string `json:"online"`
	Messages int      `json:"messages"`
}

func (n *Node) Queue(name string) (QueueInfo, error) {
	var q QueueInfo
	u, err := n.managementURL("queues/%2F/" + url.PathEscape(name))
	if err != nil {
		return q, err
	}
	req, _ := http.NewRequest(http.MethodGet, u, nil)
	req.SetBasicAuth(testUser, testPassword)
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return q, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return q, fmt.Errorf("GET %s: %s", name, resp.Status)
	}
	return q, json.NewDecoder(resp.Body).Decode(&q)
}

type clusterStatus struct {
	DiskNodes    []string `json:"disk_nodes"`
	RunningNodes []string `json:"running_nodes"`
}

func (n *Node) ClusterStatus() (clusterStatus, error) {
	var s clusterStatus
	code, out, err := n.exec(context.Background(), "rabbitmqctl", "cluster_status", "--formatter", "json")
	if err != nil {
		return s, err
	}
	if code != 0 {
		return s, fmt.Errorf("cluster_status exited %d: %s", code, out)
	}
	return s, json.Unmarshal([]byte(out[strings.Index(out, "{"):]), &s)
}

func (c *Cluster) awaitMembers(nodes []*Node, timeout time.Duration) {
	c.t.Helper()
	want := make([]string, len(nodes))
	for i, n := range nodes {
		want[i] = n.NodeName()
	}
	deadline := time.Now().Add(timeout)
	for {
		status, err := nodes[0].ClusterStatus()
		if err == nil && sameSet(status.RunningNodes, want) {
			return
		}
		if time.Now().After(deadline) {
			c.t.Fatalf("cluster never had running nodes %v; last status %+v, err %v", want, status, err)
		}
		time.Sleep(time.Second)
	}
}

func (c *Cluster) addTestUser() {
	n := c.Nodes[0]
	n.Exec("rabbitmqctl", "add_user", testUser, testPassword)
	n.Exec("rabbitmqctl", "set_user_tags", testUser, "administrator")
	n.Exec("rabbitmqctl", "set_permissions", "-p", "/", testUser, ".*", ".*", ".*")
}

func (c *Cluster) KV(key string) string {
	return strings.TrimSpace(mustExec(c.t, c.consul, "consul", "kv", "get", key))
}

func (c *Cluster) ConsulServices(service string) []consulServiceEntry {
	var entries []consulServiceEntry
	out := mustExec(c.t, c.consul, "sh", "-c", "wget -qO- --header \"X-Consul-Token: $CONSUL_HTTP_TOKEN\" http://127.0.0.1:8500/v1/health/service/"+service)
	if err := json.Unmarshal([]byte(out), &entries); err != nil {
		c.t.Fatalf("parse consul health: %v: %s", err, out)
	}
	return entries
}

type consulServiceEntry struct {
	Service struct {
		ID   string            `json:"ID"`
		Meta map[string]string `json:"Meta"`
	} `json:"Service"`
	Checks []struct {
		Status string `json:"Status"`
	} `json:"Checks"`
}

func (c *Cluster) NodeByName(nodeName string) *Node {
	for _, n := range c.Nodes {
		if n.NodeName() == nodeName {
			return n
		}
	}
	c.t.Fatalf("no node named %s", nodeName)
	return nil
}

func (c *Cluster) LiveURLs() []string {
	var urls []string
	for _, n := range c.Nodes {
		if u, err := n.amqpURL(); err == nil {
			urls = append(urls, u)
		}
	}
	return urls
}

func eventually(t testing.TB, timeout time.Duration, what string, condition func() bool) time.Duration {
	t.Helper()
	start := time.Now()
	for !condition() {
		if time.Since(start) > timeout {
			t.Fatalf("%s: not true after %s", what, timeout)
		}
		time.Sleep(200 * time.Millisecond)
	}
	return time.Since(start)
}

func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := map[string]int{}
	for _, s := range a {
		seen[s]++
	}
	for _, s := range b {
		if seen[s] == 0 {
			return false
		}
		seen[s]--
	}
	return true
}
