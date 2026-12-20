package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"pccontroller.local/controller/internal/control"
	"pccontroller.local/controller/internal/hostui"
	"pccontroller.local/controller/internal/ownedstorage"
	"pccontroller.local/controller/internal/programmer"
	"pccontroller.local/controller/internal/shell"
)

func testHostInstancePaths(t *testing.T) hostInstancePaths {
	t.Helper()
	directory := t.TempDir()
	// Darwin semaphore names are limited to 31 bytes. A full Go test name
	// exceeded that limit even though the production identity was short.
	identity := sha256.Sum256([]byte(t.Name() + directory))
	return hostInstancePaths{
		LockName: fmt.Sprintf("pc-test-%x", identity[:8]),
		LockPath: filepath.Join(directory, "host-instance.lock"),
		RecordPath: filepath.Join(
			directory,
			"host-instance.json",
		),
	}
}

func TestDefaultHostInstancePathsUseExplicitDataDirectory(t *testing.T) {
	data := filepath.Join(t.TempDir(), "service-data")
	t.Setenv("PCCONTROLLER_DATA_DIR", data)
	paths, err := defaultHostInstancePaths()
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(paths.RecordPath) != data || filepath.Dir(paths.LockPath) != data {
		t.Fatalf("host instance paths escaped explicit data directory: %+v", paths)
	}
}

func TestHostInstanceClaimSerializesDifferentIPCConfigurations(t *testing.T) {
	paths := testHostInstancePaths(t)
	first, err := claimHostInstance(paths, "web")
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()

	second, err := claimHostInstance(paths, "tui")
	if second != nil {
		_ = second.Close()
		t.Fatal("second host unexpectedly acquired the per-user claim")
	}
	if !errors.Is(err, errHostInstanceOwned) {
		t.Fatalf("second claim error=%v", err)
	}

	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	third, err := claimHostInstance(paths, "shell")
	if err != nil {
		t.Fatalf("claim was not released: %v", err)
	}
	if err := third.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestHostInstanceRecordResolvesAuthenticatedPrimaryAtDifferentEndpoint(t *testing.T) {
	paths := testHostInstancePaths(t)
	claim, err := claimHostInstance(paths, "web")
	if err != nil {
		t.Fatal(err)
	}
	defer claim.Close()

	previous := currentPrimaryEndpoint()
	defer primaryEndpoint.Store(previous)
	configured := previous
	configured.Listen = "127.0.0.1:65530"
	configured.WebSocketPath = "/instance-test"
	configured.SocketIOPath = "/instance-socket/"
	configured.AuthToken = "0123456789abcdefghijklmnopqrstuv"
	primaryEndpoint.Store(configured)

	runtime := control.New(control.Options{})
	defer runtime.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server, err := startPrimaryIPCAtWithIdentity(
		ctx,
		"127.0.0.1:0",
		runtime,
		shell.New(4),
		claim.identity,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	if err := os.WriteFile(paths.RecordPath, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := claim.publish(server.listener, configured); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(paths.RecordPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(content), `"schema"`) {
		t.Fatalf("host instance record retained a generation selector: %s", content)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(content, &fields); err != nil {
		t.Fatal(err)
	}
	fields["future_optional"] = json.RawMessage(`{"safe":true}`)
	content, err = json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.RecordPath, content, 0o600); err != nil {
		t.Fatal(err)
	}

	resolveContext, stopResolve := context.WithTimeout(context.Background(), 2*time.Second)
	defer stopResolve()
	record, err := resolveHostInstance(resolveContext, paths)
	if err != nil {
		t.Fatal(err)
	}
	if record.Listen == configured.Listen || record.Listen != server.listener.Addr().String() {
		t.Fatalf("resolved listen=%q configured=%q live=%q", record.Listen, configured.Listen, server.listener.Addr())
	}
	if record.InstanceID != claim.identity.ID || record.DelegationToken != claim.identity.Token ||
		record.DelegationToken == configured.AuthToken || record.Surface != "web" {
		t.Fatalf("resolved record=%#v", record)
	}
	if err := selectHostUpdatePrimary(resolveContext, paths); err != nil {
		t.Fatalf("select live update primary: %v", err)
	}
	if got := currentPrimaryEndpoint(); !reflect.DeepEqual(got, recordPrimaryEndpoint(record)) {
		t.Fatalf("update primary did not select the authenticated live endpoint")
	}
	fields["instance_id"] = json.RawMessage(`""`)
	content, err = json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.RecordPath, content, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readHostInstanceRecord(paths.RecordPath); err == nil {
		t.Fatal("host record without a required instance identity was accepted")
	}
	before := currentPrimaryEndpoint()
	if err := selectHostUpdatePrimary(resolveContext, paths); err == nil {
		t.Fatal("update accepted an invalid host identity")
	}
	if !reflect.DeepEqual(currentPrimaryEndpoint(), before) {
		t.Fatal("invalid host record changed the update endpoint")
	}
}

func TestHostInstanceRecordRejectsLiveEndpointWithDifferentIdentity(t *testing.T) {
	paths := testHostInstancePaths(t)
	claim, err := claimHostInstance(paths, "web")
	if err != nil {
		t.Fatal(err)
	}
	defer claim.Close()

	previous := currentPrimaryEndpoint()
	defer primaryEndpoint.Store(previous)
	configured := previous
	configured.AuthToken = "0123456789abcdefghijklmnopqrstuv"
	primaryEndpoint.Store(configured)

	runtime := control.New(control.Options{})
	defer runtime.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server, err := startPrimaryIPCAtWithIdentity(
		ctx, "127.0.0.1:0", runtime, shell.New(4), claim.identity,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	if err := claim.publish(server.listener, configured); err != nil {
		t.Fatal(err)
	}
	record, err := readHostInstanceRecord(paths.RecordPath)
	if err != nil {
		t.Fatal(err)
	}
	record.InstanceID = "ffffffffffffffffffffffffffffffff"
	encoded, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.RecordPath, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	record, err = readHostInstanceRecord(paths.RecordPath)
	if err != nil {
		t.Fatal(err)
	}

	verifyContext, stopVerify := context.WithTimeout(context.Background(), time.Second)
	defer stopVerify()
	if err := verifyHostInstanceRecord(verifyContext, record); err == nil ||
		!strings.Contains(err.Error(), "does not match") {
		t.Fatalf("tampered record verification error=%v", err)
	}
}

func TestWebURLForAppActionRoutesOnlyKnownPages(t *testing.T) {
	value, err := webURLForAppAction(
		"http://127.0.0.1:8787/",
		hostui.AppAction{Kind: "app.page", Value: "events"},
	)
	if err != nil || value != "http://127.0.0.1:8787/#/events" {
		t.Fatalf("events URL=%q err=%v", value, err)
	}
	if _, err := webURLForAppAction(
		"http://127.0.0.1:8787/",
		hostui.AppAction{Kind: "app.page", Value: "unknown"},
	); err == nil {
		t.Fatal("unknown cold Web page was accepted")
	}
	value, err = webURLForAppAction(
		"http://127.0.0.1:8787/",
		hostui.AppAction{Kind: "command", Value: "status"},
	)
	if err != nil || value != "http://127.0.0.1:8787/" {
		t.Fatalf("command URL=%q err=%v", value, err)
	}
}

func TestFreshHostInstanceClaimsDataDirectoryBeforeLock(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "host-data")
	t.Setenv("PCCONTROLLER_DATA_DIR", directory)
	claim, _, err := claimOrResolveHostInstance(t.Context(), "web")
	if err != nil {
		t.Fatal(err)
	}
	if claim == nil {
		t.Fatal("expected a fresh host claim")
	}
	defer claim.Close()
	paths, err := programmer.DefaultHostDataPaths()
	if err != nil {
		t.Fatal(err)
	}
	if err := programmer.EnsureHostDataPaths(paths); err != nil {
		t.Fatalf("host lock prevented artifact storage startup: %v", err)
	}
}

func TestInstanceRootRejectsUnmarkedUserData(t *testing.T) {
	directory := t.TempDir()
	if err := os.WriteFile(filepath.Join(directory, "existing.txt"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ensureInstanceRoot(t.Context(), directory); !errors.Is(err, ownedstorage.ErrNotOwned) {
		t.Fatalf("expected unowned directory error, got %v", err)
	}
	if entries, err := os.ReadDir(directory); err != nil || len(entries) != 1 || entries[0].Name() != "existing.txt" {
		t.Fatalf("unexpected directory contents %v: %v", entries, err)
	}
}

func TestConcurrentFirstInstanceRoot(t *testing.T) {
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 4)
	for range cap(results) {
		go func() { results <- ensureInstanceRoot(t.Context(), directory) }()
	}
	for range cap(results) {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	if err := ownedstorage.Verify(directory); err != nil {
		t.Error(err)
	}
}
