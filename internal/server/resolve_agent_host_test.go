package server

import (
	"context"
	"errors"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	pb "github.com/SiriusScan/app-agent/proto/hello"
	goapistore "github.com/SiriusScan/go-api/sirius/store"
	"go.uber.org/zap"
)

func TestIsConcreteHostIP(t *testing.T) {
	tests := []struct {
		in   string
		want bool
	}{
		{"192.168.1.1", true},
		{"::1", true},
		{"10.0.0.0/24", false},
		{"192.168.1.1-10", false},
		{"", false},
		{"example.com", false},
	}
	for _, tc := range tests {
		if got := isConcreteHostIP(tc.in); got != tc.want {
			t.Errorf("isConcreteHostIP(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestPrimaryIPMatchesTarget_CIDR(t *testing.T) {
	if !primaryIPMatchesTarget("10.0.0.5", "10.0.0.0/24") {
		t.Fatal("expected primary to match CIDR")
	}
	if primaryIPMatchesTarget("10.0.1.1", "10.0.0.0/24") {
		t.Fatal("expected out-of-range IP not to match CIDR")
	}
}

func TestResolveAgentHostIP_CIDRTargetMatchesPrimary(t *testing.T) {
	s := &Server{logger: zap.NewNop()}
	sr := &goapistore.ScanResult{
		Targets: []string{"10.0.0.0/24"},
		Hosts:   []goapistore.HostEntry{},
	}
	ip := s.resolveAgentHostIP("agent-1", "", "10.0.0.5", agentLookup{}, sr)
	if ip != "10.0.0.5" {
		t.Fatalf("got %q want 10.0.0.5", ip)
	}
}

func TestResolveAgentHostIP_DoesNotReturnCIDRString(t *testing.T) {
	s := &Server{logger: zap.NewNop()}
	sr := &goapistore.ScanResult{
		Targets: []string{"10.0.0.0/24"},
		Hosts:   []goapistore.HostEntry{},
	}
	ip := s.resolveAgentHostIP("not-a-hostname", "", "", agentLookup{}, sr)
	if ip != "" {
		t.Fatalf("expected empty host key when nothing can be resolved, got %q (must not be CIDR)", ip)
	}
	if ip == "10.0.0.0/24" {
		t.Fatal("must never return raw CIDR as host IP")
	}
}

func TestResolveAgentHostIP_MergesOntoDiscoveredHost(t *testing.T) {
	s := &Server{logger: zap.NewNop()}
	sr := &goapistore.ScanResult{
		Targets: []string{"10.0.0.0/24"},
		Hosts: []goapistore.HostEntry{
			{ID: "10.0.0.7", IP: "10.0.0.7", Hostname: "h1", Sources: []string{"network"}},
		},
	}
	ip := s.resolveAgentHostIP("agent-1", "", "", agentLookup{}, sr)
	if ip != "10.0.0.7" {
		t.Fatalf("got %q want first unclaimed discovered host 10.0.0.7", ip)
	}
}

func TestAppendAgentVulnerabilitiesDeduped(t *testing.T) {
	existing := []goapistore.VulnerabilitySummary{
		{ID: "v1", HostID: "10.0.0.1", ScanSource: "agent", AgentID: "a1"},
	}
	newOnes := []goapistore.VulnerabilitySummary{
		{ID: "v1", ScanSource: "agent", AgentID: "a1"},
		{ID: "v2", ScanSource: "agent", AgentID: "a1"},
	}
	out, added := appendAgentVulnerabilitiesDeduped(existing, newOnes, "10.0.0.1", "a1")
	if added != 1 {
		t.Fatalf("added %d want 1 (v1 duplicate skipped)", added)
	}
	if len(out) != 2 {
		t.Fatalf("len %d want 2", len(out))
	}
}

// mergeWithLookup merges a result of agent "web-01" on host "web-01.example.test".
func mergeWithLookup(t *testing.T, state *fakeScanStateStore, lookup func(context.Context, string) ([]string, error)) (*agentScanMerge, []string) {
	t.Helper()
	var mu sync.Mutex
	var names []string
	s := &Server{logger: zap.NewNop(), lookupHost: func(ctx context.Context, name string) ([]string, error) {
		mu.Lock()
		names = append(names, name)
		mu.Unlock()
		return lookup(ctx, name)
	}}
	merged, err := s.mergeAgentScanState(t.Context(), state, "web-01", "scan-a", &pb.CommandResult{},
		"web-01.example.test", "", nil, true)
	if err != nil || merged == nil {
		t.Fatalf("result not merged: %v", err)
	}
	slices.Sort(names)
	return merged, names
}

func TestHostLookupRunsOnceBeforeTheUpdate(t *testing.T) {
	state := &fakeScanStateStore{values: map[string]string{"currentScan": testScan(t, "running", "web-01")}}
	conflicts := 0
	state.beforeCAS = func(f *fakeScanStateStore, key string) {
		if conflicts++; conflicts <= 3 {
			scan := decodeTestScan(t, f.values[key])
			scan.HostsCompleted++
			f.values[key] = encodeTestScan(t, scan)
		}
	}
	merged, names := mergeWithLookup(t, state, func(_ context.Context, name string) ([]string, error) {
		if name == "web-01" {
			return []string{"192.0.2.9"}, nil
		}
		return nil, errors.New("no such host")
	})
	if merged.hostIP != "192.0.2.9" || conflicts != 4 {
		t.Fatalf("host %q after %d attempts", merged.hostIP, conflicts)
	}
	if !slices.Equal(names, []string{"web-01", "web-01.example.test"}) {
		t.Fatalf("looked up %v, want each name once", names)
	}
}

func TestHostLookupIsSkippedWithoutTargets(t *testing.T) {
	scan := decodeTestScan(t, testScan(t, "running", "web-01"))
	scan.Targets = nil
	state := &fakeScanStateStore{values: map[string]string{"currentScan": encodeTestScan(t, scan)}}
	if _, names := mergeWithLookup(t, state, func(context.Context, string) ([]string, error) { return nil, nil }); len(names) != 0 {
		t.Fatalf("looked up %v for a scan without targets", names)
	}
}

func TestBlockedHostLookupDoesNotLoseTheResult(t *testing.T) {
	state := &fakeScanStateStore{values: map[string]string{"currentScan": testScan(t, "completed", "web-01")}}
	start := time.Now()
	mergeWithLookup(t, state, func(ctx context.Context, _ string) ([]string, error) {
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
			t.Error("lookup has no time limit")
		}
		return nil, ctx.Err()
	})
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("lookups took %v, want about 1 second for both names", elapsed)
	}
	if scan := decodeTestScan(t, state.value("currentScan")); scan.Status != "completed" {
		t.Fatalf("scan %s", scan.Status)
	}
}

func TestSlowHostLookupDoesNotHideTheOtherName(t *testing.T) {
	scan := decodeTestScan(t, testScan(t, "running", "web-01"))
	scan.Hosts = []goapistore.HostEntry{{ID: "192.0.2.50", IP: "192.0.2.50"}}
	state := &fakeScanStateStore{values: map[string]string{"currentScan": encodeTestScan(t, scan)}}
	merged, _ := mergeWithLookup(t, state, func(ctx context.Context, name string) ([]string, error) {
		if name == "web-01" {
			return []string{"192.0.2.9"}, nil
		}
		<-ctx.Done()
		return nil, ctx.Err()
	})
	if merged.hostIP != "192.0.2.9" {
		t.Fatalf("findings attached to %q, want the agent's own host", merged.hostIP)
	}
}

func TestHostIsGuessedOnlyWhenDNSAnswered(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"unknown name", &net.DNSError{Err: "no such host", IsNotFound: true}, "192.0.2.50"},
		{"timeout", &net.DNSError{Err: "i/o timeout", IsTimeout: true}, ""},
		{"server failure", &net.DNSError{Err: "server misbehaving", IsTemporary: true}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scan := decodeTestScan(t, testScan(t, "running", "web-01"))
			scan.Hosts = []goapistore.HostEntry{{ID: "192.0.2.50", IP: "192.0.2.50"}}
			scan.Targets = append(scan.Targets, "192.0.2.51")
			state := &fakeScanStateStore{values: map[string]string{"currentScan": encodeTestScan(t, scan)}}
			merged, _ := mergeWithLookup(t, state, func(context.Context, string) ([]string, error) { return nil, tc.err })
			if merged.hostIP != tc.want {
				t.Fatalf("findings attached to %q, want %q", merged.hostIP, tc.want)
			}
		})
	}
}

func TestLookupFailure(t *testing.T) {
	failure := &net.DNSError{Err: "server misbehaving", IsTemporary: true}
	for _, tc := range []struct {
		name             string
		err              error
		uncertain, retry bool
	}{
		{"web-01", nil, false, false},
		{"web-01", &net.DNSError{Err: "no such host", IsNotFound: true}, false, false},
		{"web-01", failure, true, false},
		{"web-01.example.test", failure, true, true},
		{"web-01", &net.DNSError{Err: "i/o timeout", IsTimeout: true}, true, true},
		{"web-01", &net.DNSError{Err: "dial udp: connection refused", IsTemporary: true}, true, true},
		{"web-01", context.DeadlineExceeded, true, true},
	} {
		if uncertain, retry := lookupFailure(tc.name, tc.err); uncertain != tc.uncertain || retry != tc.retry {
			t.Errorf("%s, %v: uncertain %v, retry %v", tc.name, tc.err, uncertain, retry)
		}
	}
}
