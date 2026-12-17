package server

import (
	"context"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nano-harness/nano-cloud/pkg/worker"
	runtimev1 "github.com/nano-harness/nano-cloud/proto/runtime/v1"
	"github.com/sirupsen/logrus"
)

func TestBootstrapFromRemote_PairingFlow(t *testing.T) {
	storeDir := t.TempDir()
	srv := NewGatewayServerWithLogger(":0", "dev-token", storeDir, logrus.New())
	ts := httptest.NewServer(srv.router)
	defer ts.Close()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http")
	stateDir := t.TempDir()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	t.Setenv("NANO_CLOUD_BOOTSTRAP_TEST", "first-env")
	runtimes := map[string]worker.RuntimeConfig{
		"nano_agent": {
			Runner:  "exec",
			Image:   "unused-for-exec",
			Command: []string{"/bin/sh", "-c", `printf '%s:%s' "$PROMPT" "$NANO_CLOUD_BOOTSTRAP_TEST"`},
		},
	}

	// Run bootstrap in a goroutine because it blocks waiting for approval
	errCh := make(chan error, 1)
	cfgCh := make(chan *worker.Config, 1)

	go func() {
		cfg, err := worker.BootstrapFromRemote(ctx, worker.BootstrapConfig{
			RelayURL:       wsURL,
			StateDir:       stateDir,
			WorkspaceRoot:  filepath.Join(stateDir, "workspaces"),
			Labels:         []string{"docker-desktop"},
			EnvPassthrough: []string{"NANO_CLOUD_BOOTSTRAP_TEST"},
			Runtimes:       runtimes,
		})
		if err != nil {
			errCh <- err
			return
		}
		cfgCh <- cfg
	}()

	// Wait a bit for the request to be created
	var pairingID string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		reqs, err := srv.configStore.ListPairingRequests()
		if err == nil && len(reqs) > 0 {
			pairingID = reqs[0].ID
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	if pairingID == "" {
		t.Fatalf("timeout waiting for pairing request creation")
	}

	// Approve it
	if err := srv.configStore.ApprovePairingRequest(pairingID); err != nil {
		t.Fatalf("ApprovePairingRequest: %v", err)
	}

	// Wait for bootstrap to complete
	select {
	case err := <-errCh:
		t.Fatalf("BootstrapFromRemote failed: %v", err)
	case cfg := <-cfgCh:
		if cfg.RelayURL != wsURL {
			t.Fatalf("relay url mismatch: got=%q want=%q", cfg.RelayURL, wsURL)
		}
		if cfg.Token == "" {
			t.Fatalf("expected worker token")
		}
		if cfg.WorkerID == "" {
			t.Fatalf("expected server-assigned worker id")
		}
		if len(cfg.Runtimes) != 1 || len(cfg.EnvPassthrough) != 1 {
			t.Fatalf("bootstrap dropped runtime configuration: %+v", cfg)
		}

		workerCtx, stopWorker := context.WithCancel(ctx)
		defer stopWorker()
		workerErr := make(chan error, 1)
		go func() {
			workerErr <- worker.New(cfg).Start(workerCtx)
		}()

		deadline = time.Now().Add(5 * time.Second)
		for {
			srv.mu.RLock()
			session := srv.workers[cfg.WorkerID]
			srv.mu.RUnlock()
			if session != nil {
				if len(session.Hello.SupportedRuntimes) != 1 || session.Hello.SupportedRuntimes[0] != runtimev1.Runtime_RUNTIME_NANO_AGENT {
					t.Fatalf("hello runtimes = %v", session.Hello.SupportedRuntimes)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("timeout waiting for worker hello")
			}
			time.Sleep(20 * time.Millisecond)
		}

		runID := createQueuedRun(t, ts.URL, "dev-token", cfg.WorkerID, "first-run")
		events, err := collectRunEvents(ctx, ts.URL, "dev-token", runID)
		if err != nil {
			t.Fatalf("collect first run events: %v", err)
		}
		var output strings.Builder
		completed := false
		for _, envelope := range events {
			event := envelope.GetRunEvent()
			if event.GetAssistantDelta() != nil {
				output.WriteString(event.GetAssistantDelta().Text)
			}
			if event.GetCompleted() != nil {
				completed = event.GetCompleted().Success
			}
		}
		if output.String() != "first-run:first-env\n" || !completed {
			t.Fatalf("first run output=%q completed=%t", output.String(), completed)
		}

		// Verify resume capability
		cfg2, err := worker.BootstrapFromRemote(ctx, worker.BootstrapConfig{
			RelayURL:       wsURL,
			StateDir:       stateDir,
			WorkspaceRoot:  cfg.WorkspaceRoot,
			EnvPassthrough: cfg.EnvPassthrough,
			Runtimes:       cfg.Runtimes,
		})
		if err != nil {
			t.Fatalf("BootstrapFromRemote (resume): %v", err)
		}
		if cfg2.WorkerID != cfg.WorkerID {
			t.Fatalf("worker id mismatch after resume: got=%q want=%q", cfg2.WorkerID, cfg.WorkerID)
		}
		if cfg2.Token != cfg.Token {
			t.Fatalf("worker token mismatch after resume")
		}
	case <-ctx.Done():
		t.Fatalf("timeout waiting for bootstrap completion")
	}
}
