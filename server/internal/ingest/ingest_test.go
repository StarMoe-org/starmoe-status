package ingest_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/StarMoe-org/starmoe-status/pkg/protocol"
	"github.com/StarMoe-org/starmoe-status/server/internal/alert"
	"github.com/StarMoe-org/starmoe-status/server/internal/config"
	"github.com/StarMoe-org/starmoe-status/server/internal/ingest"
	"github.com/StarMoe-org/starmoe-status/server/internal/store"
)

func TestEvaluateNodeHealth(t *testing.T) {
	// Healthy
	st, _ := ingest.EvaluateNodeHealth(protocol.HeartbeatPayload{
		Cluster:     "DE",
		HostMetrics: protocol.HostMetrics{RootDiskPct: 70, MemUsedPct: 50},
	})
	if st != protocol.StateUp {
		t.Fatalf("expected up, got %s", st)
	}

	// Disk 86% -> degraded
	st, _ = ingest.EvaluateNodeHealth(protocol.HeartbeatPayload{
		Cluster:     "DE",
		HostMetrics: protocol.HostMetrics{RootDiskPct: 86},
	})
	if st != protocol.StateDegraded {
		t.Fatalf("expected degraded for 86%% disk, got %s", st)
	}

	// Invalid extra-storage mount -> down
	st, _ = ingest.EvaluateNodeHealth(protocol.HeartbeatPayload{
		Cluster: "DE",
		HostMetrics: protocol.HostMetrics{
			RootDiskPct: 60,
			Mounts:      []protocol.MountCheck{{Path: "/mnt/extra-storage", Device: "/dev/vda1", ExpectedDevice: "/dev/vdb1", OK: false}},
		},
	})
	if st != protocol.StateDown {
		t.Fatalf("expected down for invalid mount, got %s", st)
	}
}

func TestHeartbeatAndDeadMansSwitch(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "ingest.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := &config.Config{
		EmailPolicy:          "off",
		HeartbeatDegradedSec: 120,
		HeartbeatDownSec:     180,
		Monitors: []config.MonitorConfig{
			{ID: "infra-us", Name: "美国节点", GroupKey: "infra", Kind: protocol.KindAgentNode, Cluster: "US", Visibility: "public", Severity: "P0"},
			{ID: "pjsk-servers", Name: "游戏数据服务", GroupKey: "moesekai", Kind: protocol.KindAgentDeep, Cluster: "US", Visibility: "public", Severity: "P0"},
		},
	}
	if err := st.SyncMonitors(ctx, cfg.Monitors); err != nil {
		t.Fatal(err)
	}

	al := alert.New(st, cfg, nil)
	in := ingest.New(st, al, cfg, nil)

	t0 := time.Now().Unix()
	sess := 2
	if err := in.ProcessHeartbeat(ctx, protocol.HeartbeatPayload{
		Cluster:     "US",
		Timestamp:   t0,
		HostMetrics: protocol.HostMetrics{CPULoad1: 1.2, MemUsedPct: 60, RootDiskPct: 50},
		DeepChecks: []protocol.DeepCheckResult{
			{
				MonitorID: "pjsk-servers",
				State:     protocol.StateUp,
				SubItems: []protocol.SubItemStatus{
					{Key: "jp", Label: "日服 (JP)", State: protocol.StateUp, ActiveSessions: &sess},
				},
			},
		},
	}, t0); err != nil {
		t.Fatalf("ProcessHeartbeat: %v", err)
	}

	infraUS, _ := st.GetMonitor(ctx, "infra-us")
	if infraUS.CurrentState != protocol.StateUp {
		t.Fatalf("expected infra-us up, got %s", infraUS.CurrentState)
	}

	// Simulate 200s elapsed (> 180s down threshold) -> Dead-Man's-Switch triggers down + topology suppression.
	if err := in.CheckDeadMansSwitch(ctx, t0+200); err != nil {
		t.Fatalf("CheckDeadMansSwitch: %v", err)
	}
	infraUS, _ = st.GetMonitor(ctx, "infra-us")
	if infraUS.CurrentState != protocol.StateDown {
		t.Fatalf("expected infra-us down after DMS timeout, got %s", infraUS.CurrentState)
	}
	if !al.IsClusterDown("US") {
		t.Fatalf("expected topology suppression enabled for US")
	}
}

func newNodeIngestor(t *testing.T, ignore []string) (*ingest.Ingestor, *store.Store) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "node.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	cfg := &config.Config{
		EmailPolicy:          "off",
		HeartbeatDegradedSec: 120,
		HeartbeatDownSec:     180,
		NodeIgnoreNamespaces: ignore,
		Monitors: []config.MonitorConfig{
			{ID: "infra-jp1", Name: "日本一节点", GroupKey: "infra", Kind: protocol.KindAgentNode, Cluster: "JP1", Visibility: "public", Severity: "P0"},
		},
	}
	if err := st.SyncMonitors(ctx, cfg.Monitors); err != nil {
		t.Fatal(err)
	}
	return ingest.New(st, alert.New(st, cfg, nil), cfg, nil), st
}

func heartbeat(pods ...protocol.UnhealthyPod) protocol.HeartbeatPayload {
	return protocol.HeartbeatPayload{
		Cluster:       "JP1",
		HostMetrics:   protocol.HostMetrics{RootDiskPct: 50, MemUsedPct: 40},
		UnhealthyPods: pods,
	}
}

func TestNodeStateDebounce(t *testing.T) {
	ctx := context.Background()
	in, st := newNodeIngestor(t, nil)
	bad := protocol.UnhealthyPod{Namespace: "apps", Name: "api-1", Phase: "Running", Ready: "0/1"}

	state := func() string {
		m, err := st.GetMonitor(ctx, "infra-jp1")
		if err != nil {
			t.Fatal(err)
		}
		return m.CurrentState
	}
	send := func(ts int64, p protocol.HeartbeatPayload) {
		if err := in.ProcessHeartbeat(ctx, p, ts); err != nil {
			t.Fatalf("ProcessHeartbeat: %v", err)
		}
	}

	t0 := time.Now().Unix()
	send(t0, heartbeat())
	if got := state(); got != protocol.StateUp {
		t.Fatalf("first healthy heartbeat: want up, got %s", got)
	}

	// One or two unhealthy heartbeats in a row keep the node up.
	send(t0+60, heartbeat(bad))
	send(t0+120, heartbeat(bad))
	if got := state(); got != protocol.StateUp {
		t.Fatalf("after 2 unhealthy heartbeats: want up, got %s", got)
	}
	// A healthy heartbeat resets the count.
	send(t0+180, heartbeat())
	send(t0+240, heartbeat(bad))
	send(t0+300, heartbeat(bad))
	if got := state(); got != protocol.StateUp {
		t.Fatalf("count should reset after a healthy heartbeat, got %s", got)
	}
	// The third in a row degrades it.
	send(t0+360, heartbeat(bad))
	if got := state(); got != protocol.StateDegraded {
		t.Fatalf("after 3 unhealthy heartbeats: want degraded, got %s", got)
	}

	// Recovery needs two healthy heartbeats in a row.
	send(t0+420, heartbeat())
	if got := state(); got != protocol.StateDegraded {
		t.Fatalf("after 1 healthy heartbeat: want degraded, got %s", got)
	}
	send(t0+480, heartbeat())
	if got := state(); got != protocol.StateUp {
		t.Fatalf("after 2 healthy heartbeats: want up, got %s", got)
	}
}

func TestNodeIgnoresNamespacesAndRemoteArgoApps(t *testing.T) {
	ctx := context.Background()
	in, st := newNodeIngestor(t, []string{"vpngate-proxy"})
	remote, local := false, true

	p := heartbeat(protocol.UnhealthyPod{Namespace: "vpngate-proxy", Name: "vpngate-jp-abc", Phase: "Running", Ready: "0/1"})
	p.ArgoCDUnhealthy = []protocol.ArgoCDAppStatus{
		{Name: "us2-cert-manager", SyncStatus: "Synced", HealthStatus: "Progressing", InCluster: &remote},
	}
	t0 := time.Now().Unix()
	for i := int64(0); i < 5; i++ {
		if err := in.ProcessHeartbeat(ctx, p, t0+i*60); err != nil {
			t.Fatal(err)
		}
	}
	m, _ := st.GetMonitor(ctx, "infra-jp1")
	if m.CurrentState != protocol.StateUp {
		t.Fatalf("ignored pod and remote app should not degrade the node, got %s (%s)", m.CurrentState, m.LastMessage)
	}

	// Apps on this cluster, and apps from agents that do not report InCluster, still count.
	for _, inCluster := range []*bool{&local, nil} {
		p2 := heartbeat()
		p2.ArgoCDUnhealthy = []protocol.ArgoCDAppStatus{{Name: "de-zeabur", SyncStatus: "OutOfSync", HealthStatus: "Healthy", InCluster: inCluster}}
		in2, store2 := newNodeIngestor(t, []string{"vpngate-proxy"})
		for i := int64(0); i < 3; i++ {
			if err := in2.ProcessHeartbeat(ctx, p2, t0+i*60); err != nil {
				t.Fatal(err)
			}
		}
		m, _ := store2.GetMonitor(ctx, "infra-jp1")
		if m.CurrentState != protocol.StateDegraded {
			t.Fatalf("in-cluster app (InCluster=%v) should degrade the node, got %s", inCluster, m.CurrentState)
		}
	}
}
