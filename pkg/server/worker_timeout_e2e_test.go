package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nano-harness/nano-cloud/pkg/worker"
	"github.com/sirupsen/logrus"
)

func TestWorkerRunTimeoutCleansExecProcess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("exec fixture uses a Unix shell")
	}

	srv := NewGatewayServerWithLogger(":0", "dev-token", t.TempDir(), logrus.New())
	gateway := httptest.NewServer(srv.router)
	defer gateway.Close()
	workerID, workerToken := pairWorkerAndResolveID(t, gateway.URL, "dev-token")

	pidFile := filepath.Join(t.TempDir(), "run.pid")
	childPidFile := filepath.Join(t.TempDir(), "child.pid")
	cfg := &worker.Config{
		RelayURL:      "ws" + strings.TrimPrefix(gateway.URL, "http"),
		Token:         workerToken,
		WorkerID:      workerID,
		WorkspaceRoot: t.TempDir(),
		Runtimes: map[string]worker.RuntimeConfig{
			"nano_agent": {
				Runner:  "exec",
				Image:   "unused-for-exec",
				Command: []string{"/bin/sh", "-c", `printf %s "$$" > "$PID_FILE"; sleep 30 & child=$!; printf %s "$child" > "$CHILD_PID_FILE"; wait`},
				Env: map[string]string{
					"PID_FILE":       pidFile,
					"CHILD_PID_FILE": childPidFile,
				},
			},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	workerErr := make(chan error, 1)
	go func() {
		workerErr <- worker.New(cfg).Start(ctx)
	}()

	response, status, message := srv.createRun(createRunRequest{
		Runtime:        "nano_agent",
		Prompt:         "wait for timeout",
		WorkerID:       workerID,
		TimeoutSeconds: 1,
	})
	if status != http.StatusOK {
		t.Fatalf("create run status=%d message=%s", status, message)
	}
	events, err := collectRunEvents(ctx, gateway.URL, "dev-token", response.RunID)
	if err != nil {
		t.Fatalf("collect timeout events: %v", err)
	}

	timedOut := false
	completed := false
	for _, envelope := range events {
		event := envelope.GetRunEvent()
		if event.GetError() != nil && event.GetError().Code == "RUN_TIMEOUT" {
			timedOut = true
		}
		if event.GetCompleted() != nil {
			completed = !event.GetCompleted().Success && event.GetCompleted().ExitCode == 124
		}
	}
	if !timedOut || !completed {
		t.Fatalf("timeout events missing: timedOut=%t completed=%t", timedOut, completed)
	}

	for _, path := range []string{pidFile, childPidFile} {
		rawPID, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read exec pid from %s: %v", path, err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
		if err != nil {
			t.Fatalf("parse exec pid: %v", err)
		}
		process, err := os.FindProcess(pid)
		if err != nil {
			t.Fatalf("find exec process: %v", err)
		}
		if err := process.Signal(syscall.Signal(0)); !errors.Is(err, syscall.ESRCH) && !errors.Is(err, os.ErrProcessDone) {
			t.Fatalf("timed-out process %d is still running: signal error=%v", pid, err)
		}
	}
}
