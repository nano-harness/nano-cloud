package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/nano-harness/nano-cloud/pkg/worker/runtime"
	runtimev1 "github.com/nano-harness/nano-cloud/proto/runtime/v1"
	"github.com/sirupsen/logrus"
	"google.golang.org/protobuf/proto"
)

const (
	writeWait         = 10 * time.Second
	pongWait          = 60 * time.Second
	pingPeriod        = (pongWait * 9) / 10
	defaultRunTimeout = 5 * time.Minute
	cleanupTimeout    = 5 * time.Second
)

type Worker struct { //nolint:revive
	cfgMu  sync.RWMutex
	cfg    *Config
	logger *logrus.Logger

	conn    *websocket.Conn
	writeMu sync.Mutex

	mu   sync.Mutex
	runs map[string]*runState
	seq  uint64
}

type runState struct {
	streamID    string
	cancel      context.CancelFunc
	done        atomic.Bool
	cleanupOnce sync.Once
	proc        *DockerProcess
	netProc     *DockerProcess
	netName     string
	logs        *DockerLogStream
	cmd         *exec.Cmd
}

func redactSensitive(s string) string {
	r := s
	if idx := strings.Index(r, "Incorrect API key provided: "); idx >= 0 {
		j := idx + len("Incorrect API key provided: ")
		end := j
		for end < len(r) && r[end] != ' ' && r[end] != '"' && r[end] != ',' && r[end] != '\n' {
			end++
		}
		r = r[:j] + "[redacted]" + r[end:]
	}
	return r
}

// openLogFiles opens agent log files in the workspace directory and optionally
// in the centralized log directory.  It returns two file slices: one for stdout
// and one for stderr.  The caller must close all returned files.
func openLogFiles(workspaceDir string, logDir string) (stdoutFiles []*os.File, stderrFiles []*os.File) {
	openLog := func(dir, name string) *os.File {
		f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			logrus.Warnf("failed to open log file %s/%s: %v", dir, name, err)
			return nil
		}
		return f
	}
	if f := openLog(workspaceDir, "agent.stdout.log"); f != nil {
		stdoutFiles = append(stdoutFiles, f)
	}
	if f := openLog(workspaceDir, "agent.stderr.log"); f != nil {
		stderrFiles = append(stderrFiles, f)
	}
	if logDir != "" {
		if f := openLog(logDir, "agent.stdout.log"); f != nil {
			stdoutFiles = append(stdoutFiles, f)
		}
		if f := openLog(logDir, "agent.stderr.log"); f != nil {
			stderrFiles = append(stderrFiles, f)
		}
	}
	return stdoutFiles, stderrFiles
}

func closeLogFiles(files []*os.File) {
	for _, f := range files {
		if f != nil {
			_ = f.Close()
		}
	}
}

func writeToLogFiles(files []*os.File, line string) {
	for _, f := range files {
		if f != nil {
			_, _ = f.WriteString(line)
		}
	}
}

func New(cfg *Config) *Worker { //nolint:revive
	l := logrus.New()
	l.SetOutput(os.Stdout)
	return &Worker{
		cfg:    cfg,
		logger: l,
		runs:   make(map[string]*runState),
	}
}

func (w *Worker) getConfig() *Config {
	w.cfgMu.RLock()
	defer w.cfgMu.RUnlock()
	return w.cfg
}

func (w *Worker) nextSeq() uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.seq++
	return w.seq
}

func (w *Worker) dial(ctx context.Context) (*websocket.Conn, error) {
	cfg := w.getConfig()
	u, err := url.Parse(cfg.RelayURL)
	if err != nil {
		return nil, err
	}
	// Normalize port: default to 8081 when none is specified, consistent with
	// httpBaseURLFromRelayURL and normalize_relay_url in connect.sh.  Without
	// this, a portless relay URL would fall back to the scheme default (80 for
	// ws://, 443 for wss://) instead of the gateway's standard port, causing a
	// 502 error on the WebSocket handshake.
	if u.Port() == "" && u.Hostname() != "" {
		u.Host = net.JoinHostPort(u.Hostname(), "8081")
	}
	u.Path = "/v1/worker/connect"
	dialer := websocket.Dialer{}
	headers := http.Header{}
	if cfg.Token != "" {
		headers.Set("Authorization", "Bearer "+cfg.Token)
	}
	conn, _, err := dialer.DialContext(ctx, u.String(), headers)
	if err != nil {
		return nil, err
	}
	return conn, nil
}

func (w *Worker) Start(ctx context.Context) error { //nolint:revive
	w.cfgMu.Lock()
	if w.cfg.WorkerID == "" {
		w.cfg.WorkerID = fmt.Sprintf("worker-%d", time.Now().UnixNano())
	}
	if w.cfg.Name == "" {
		w.cfg.Name = fmt.Sprintf("nano-sandbox-%s", runtime.Sanitize(w.cfg.WorkerID))
	}
	if w.cfg.Version == "" {
		w.cfg.Version = "1.0"
	}
	if w.cfg.WorkspaceRoot == "" {
		w.cfg.WorkspaceRoot = filepath.Join(os.TempDir(), "nano-workspaces")
	}
	workspaceRoot := w.cfg.WorkspaceRoot
	w.cfgMu.Unlock()

	if err := os.MkdirAll(workspaceRoot, 0o755); err != nil {
		return err
	}

	w.logger.Infof("Worker %s starting...", w.cfg.WorkerID)

	backoff := 1 * time.Second
	maxBackoff := 30 * time.Second

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		err := w.connectAndServe(ctx)
		if err == nil {
			return nil
		}
		w.logger.Errorf("Worker disconnected: %v. Reconnecting in %v...", err, backoff)

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}

		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

func (w *Worker) connectAndServe(parentCtx context.Context) error {
	ctx, cancel := context.WithCancel(parentCtx)
	defer cancel()

	conn, err := w.dial(ctx)
	if err != nil {
		return err
	}
	cfg := w.getConfig()
	w.logger.Infof("Worker %s successfully connected to gateway %s", cfg.WorkerID, cfg.RelayURL)

	w.writeMu.Lock()
	w.conn = conn
	w.writeMu.Unlock()
	defer conn.Close() //nolint:errcheck

	conn.SetReadDeadline(time.Now().Add(pongWait))                                                         //nolint:errcheck
	conn.SetPongHandler(func(string) error { conn.SetReadDeadline(time.Now().Add(pongWait)); return nil }) //nolint:errcheck

	go func() {
		ticker := time.NewTicker(pingPeriod)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				w.writeMu.Lock()
				conn.SetWriteDeadline(time.Now().Add(writeWait)) //nolint:errcheck
				if err := conn.WriteMessage(websocket.PingMessage, nil); err != nil {
					w.writeMu.Unlock()
					return
				}
				w.writeMu.Unlock()
			}
		}
	}()

	cfg = w.getConfig()

	hello := &runtimev1.WorkerHello{
		Name:              cfg.Name,
		Version:           cfg.Version,
		Labels:            cfg.Labels,
		SupportedRuntimes: w.supportedRuntimes(),
		Capacity:          &runtimev1.Capacity{},
		Docker:            &runtimev1.DockerInfo{},
	}
	if err := w.writeEnvelope(&runtimev1.Envelope{
		ProtocolVersion: "1.0",
		WorkerId:        cfg.WorkerID,
		Seq:             w.nextSeq(),
		Message:         &runtimev1.Envelope_WorkerHello{WorkerHello: hello},
	}); err != nil {
		return err
	}

	go w.heartbeatLoop(ctx)

	for {
		env, err := w.readEnvelope()
		if err != nil {
			return err
		}
		conn.SetReadDeadline(time.Now().Add(pongWait)) //nolint:errcheck

		if req := env.GetRunRequest(); req != nil {
			streamID := env.StreamId
			if streamID == "" {
				streamID = fmt.Sprintf("run-%d", time.Now().UnixNano())
			}
			go w.handleRunRequest(ctx, streamID, req)
			continue
		}
		if cancel := env.GetCancelRequest(); cancel != nil {
			streamID := env.StreamId
			go w.handleCancel(streamID, cancel.Reason)
			continue
		}
	}
}

func (w *Worker) supportedRuntimes() []runtimev1.Runtime {
	cfg := w.getConfig()
	if len(cfg.Runtimes) == 0 {
		return []runtimev1.Runtime{runtimev1.Runtime_RUNTIME_CUSTOM}
	}

	normalizeKey := func(k string) string {
		k = strings.ToLower(strings.TrimSpace(k))
		k = strings.ReplaceAll(k, "-", "_")
		return k
	}

	available := make(map[string]struct{}, len(cfg.Runtimes))
	for k := range cfg.Runtimes {
		available[normalizeKey(k)] = struct{}{}
	}

	runtimes := make([]runtimev1.Runtime, 0, len(available))
	used := make(map[string]struct{}, 4)

	priority := []struct {
		key string
		rt  runtimev1.Runtime
	}{
		{key: "nano_agent", rt: runtimev1.Runtime_RUNTIME_NANO_AGENT},
		{key: "claude_code", rt: runtimev1.Runtime_RUNTIME_CLAUDE_CODE},
		{key: "opencode", rt: runtimev1.Runtime_RUNTIME_OPENCODE},
	}
	for _, p := range priority {
		if _, ok := available[p.key]; ok {
			runtimes = append(runtimes, p.rt)
			used[p.key] = struct{}{}
		}
	}

	unknownKeys := make([]string, 0, len(available))
	for k := range available {
		if _, ok := used[k]; ok {
			continue
		}
		unknownKeys = append(unknownKeys, k)
	}
	sort.Strings(unknownKeys)
	if len(unknownKeys) > 0 {
		runtimes = append(runtimes, runtimev1.Runtime_RUNTIME_CUSTOM)
	}

	if len(runtimes) == 0 {
		return []runtimev1.Runtime{runtimev1.Runtime_RUNTIME_CUSTOM}
	}
	return runtimes
}

func resolveHostBindPath(hostRoot string, containerRoot string, containerPath string) (string, error) {
	if hostRoot == "" || containerRoot == "" || containerPath == "" {
		return "", nil
	}
	rel, err := filepath.Rel(containerRoot, containerPath)
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(rel, ".."+string(filepath.Separator)) || rel == ".." {
		return "", fmt.Errorf("path %s is outside container root %s", containerPath, containerRoot)
	}
	return filepath.Join(hostRoot, rel), nil
}

func (w *Worker) heartbeatLoop(ctx context.Context) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			cfg := w.getConfig()
			_ = w.writeEnvelope(&runtimev1.Envelope{
				ProtocolVersion: "1.0",
				WorkerId:        cfg.WorkerID,
				Seq:             w.nextSeq(),
				Message: &runtimev1.Envelope_WorkerHeartbeat{WorkerHeartbeat: &runtimev1.WorkerHeartbeat{
					UnixMillis: uint64(time.Now().UnixMilli()),
					Current:    &runtimev1.Capacity{},
				}},
			})
		}
	}
}

func (w *Worker) handleCancel(streamID string, reason string) {
	w.mu.Lock()
	rs := w.runs[streamID]
	w.mu.Unlock()
	if rs == nil {
		return
	}
	if !rs.done.CompareAndSwap(false, true) {
		return
	}
	if rs.cancel != nil {
		rs.cancel()
	}
	w.cleanupRun(rs)
	_ = w.sendStatus(streamID, "cancelled", reason)
	_ = w.sendCompleted(streamID, false, 137, `{"reason":"cancelled"}`)
}

func (w *Worker) cleanupRun(rs *runState) {
	rs.cleanupOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
		defer cancel()

		w.mu.Lock()
		logs := rs.logs
		proc := rs.proc
		netProc := rs.netProc
		netName := rs.netName
		cmd := rs.cmd
		w.mu.Unlock()

		if logs != nil {
			_ = logs.Stop()
		}
		_ = killExecCommand(cmd)
		for _, process := range []*DockerProcess{proc, netProc} {
			if process == nil {
				continue
			}
			_ = process.Stop(ctx)
			target := process.ContainerID
			if target == "" {
				target = process.Container
			}
			_ = DockerRemove(ctx, target)
		}
		if netName != "" {
			_ = DockerNetworkRemove(ctx, netName)
		}
	})
}

func (w *Worker) trackDockerLogs(rs *runState, ctx context.Context, container string, onLine func(bool, string)) {
	logs, _ := DockerLogsFollow(ctx, container, onLine)
	w.mu.Lock()
	rs.logs = logs
	w.mu.Unlock()
}

func (w *Worker) handleRunRequest(parent context.Context, streamID string, req *runtimev1.RunRequest) {
	timeout := defaultRunTimeout
	if policy := req.GetPolicy(); policy != nil && policy.TimeoutSeconds > 0 {
		timeout = time.Duration(policy.TimeoutSeconds) * time.Second
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	rs := &runState{streamID: streamID, cancel: cancel}
	w.mu.Lock()
	w.runs[streamID] = rs
	w.mu.Unlock()
	defer func() {
		if ctx.Err() != nil {
			w.cleanupRun(rs)
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) && rs.done.CompareAndSwap(false, true) {
			_ = w.sendError(streamID, "RUN_TIMEOUT", fmt.Sprintf("run exceeded %s", timeout), "")
			_ = w.sendCompleted(streamID, false, 124, `{"reason":"timeout"}`)
		}
		w.mu.Lock()
		delete(w.runs, streamID)
		w.mu.Unlock()
	}()

	if ctx.Err() != nil || rs.done.Load() {
		return
	}

	_ = w.sendStatus(streamID, "starting", "")

	cfg := w.getConfig()

	workspaceID := req.GetWorkspace().GetWorkspaceId()
	if workspaceID == "" {
		workspaceID = streamID
	}
	workspaceDir := filepath.Join(cfg.WorkspaceRoot, runtime.Sanitize(workspaceID))
	if err := os.MkdirAll(workspaceDir, 0o755); err != nil {
		_ = w.sendError(streamID, "WORKSPACE_CREATE_FAILED", err.Error(), "")
		_ = w.sendCompleted(streamID, false, 1, "")
		return
	}
	metaPath := filepath.Join(workspaceDir, ".nano-workspace.json")
	wsMeta, _ := json.Marshal(map[string]string{"run_id": streamID, "workspace_id": workspaceID})
	_ = os.WriteFile(metaPath, wsMeta, 0o644)

	// Set up centralized log directory if configured
	logDir := ""
	if cfg.LogRoot != "" {
		logRoot := filepath.Clean(cfg.LogRoot)
		sanitizedStreamID := runtime.Sanitize(streamID)
		candidateDir := filepath.Join(logRoot, sanitizedStreamID)
		logDir = filepath.Clean(candidateDir)

		// Ensure the resolved log directory stays within the configured log root
		logRootWithSep := logRoot + string(os.PathSeparator)
		logDirWithSep := logDir + string(os.PathSeparator)
		if !strings.HasPrefix(logDirWithSep, logRootWithSep) {
			w.logger.Warnf("resolved log directory %s escapes log root %s; disabling logging for this run", logDir, logRoot)
			logDir = ""
		} else if err := os.MkdirAll(logDir, 0o755); err != nil {
			w.logger.Warnf("failed to create log directory %s: %v", logDir, err)
			logDir = ""
		} else {
			runMeta, _ := json.Marshal(map[string]string{
				"run_id":       streamID,
				"workspace_id": workspaceID,
				"started_at":   time.Now().UTC().Format(time.RFC3339),
			})
			_ = os.WriteFile(filepath.Join(logDir, ".nano-run.json"), runMeta, 0o644)
		}
	}

	runtimeKey := strings.ToLower(strings.TrimPrefix(req.Runtime.String(), "RUNTIME_"))
	runtimeCfg, ok := cfg.Runtimes[runtimeKey]
	if !ok {
		runtimeCfg, ok = cfg.Runtimes[strings.ReplaceAll(runtimeKey, "_", "-")]
	}
	if !ok {
		_ = w.sendError(streamID, "RUNTIME_NOT_CONFIGURED", fmt.Sprintf("runtime=%s", runtimeKey), "")
		if rs.done.CompareAndSwap(false, true) {
			_ = w.sendCompleted(streamID, false, 2, "")
		}
		return
	}

	// Runtime Adapter Selection
	var adapter runtime.RuntimeAdapter
	baseAdapter := runtime.BaseAdapter{
		Image:   runtimeCfg.Image,
		Command: runtimeCfg.Command,
		Env:     runtimeCfg.Env,
	}

	// Add EnvPassthrough to base adapter env
	for _, k := range cfg.EnvPassthrough {
		if v := os.Getenv(k); v != "" {
			if baseAdapter.Env == nil {
				baseAdapter.Env = make(map[string]string)
			}
			baseAdapter.Env[k] = v
		}
	}

	if runtimeKey == "nano_agent" {
		adapter = &runtime.NanoAgentAdapter{
			BaseAdapter: baseAdapter,
			EnvFile:     runtimeCfg.EnvFile,
		}
	} else {
		adapter = &baseAdapter
	}

	var runHostWorkspacePath string
	if cfg.HostWorkspaceRoot != "" {
		hostPath, hostErr := resolveHostBindPath(cfg.HostWorkspaceRoot, cfg.WorkspaceRoot, workspaceDir)
		if hostErr == nil {
			runHostWorkspacePath = hostPath
		} else {
			w.logger.Warnf("failed to resolve host path for workspace: %v", hostErr)
		}
	}

	runHostAgentConfigPath := cfg.AgentConfigPath
	if cfg.HostStateRoot != "" && cfg.StateDir != "" && cfg.AgentConfigPath != "" {
		hostCfgPath, hostErr := resolveHostBindPath(cfg.HostStateRoot, cfg.StateDir, cfg.AgentConfigPath)
		if hostErr == nil {
			runHostAgentConfigPath = hostCfgPath
		} else {
			w.logger.Warnf("failed to resolve host path for agent config: %v", hostErr)
		}
	}

	spec, err := adapter.BuildSpec(ctx, req, runtime.ContextInfo{
		StreamID:          streamID,
		WorkspaceDir:      workspaceDir,
		HostWorkspacePath: runHostWorkspacePath,
		WorkerID:          cfg.WorkerID,
		AgentConfigPath:   runHostAgentConfigPath,
		AgentConfigDest:   runtimeCfg.AgentConfigDest,
	})
	if err != nil {
		_ = w.sendError(streamID, "RUNTIME_SPEC_BUILD_FAILED", err.Error(), "")
		if rs.done.CompareAndSwap(false, true) {
			_ = w.sendCompleted(streamID, false, 2, "")
		}
		return
	}

	runner := strings.ToLower(strings.TrimSpace(runtimeCfg.Runner))
	if runner == "" {
		runner = "docker"
	}

	containerName := fmt.Sprintf("%s-%s", runtime.Sanitize(cfg.WorkerID), runtime.Sanitize(streamID))
	env := spec.Env
	cmd := spec.Command
	mounts := spec.Mounts

	if runner == "exec" {
		if len(cmd) == 0 {
			_ = w.sendError(streamID, "EXEC_COMMAND_EMPTY", fmt.Sprintf("runtime=%s", runtimeKey), "")
			if rs.done.CompareAndSwap(false, true) {
				_ = w.sendCompleted(streamID, false, 3, "")
			}
			return
		}

		if ctx.Err() != nil || rs.done.Load() {
			return
		}

		localCmd := exec.CommandContext(ctx, cmd[0], cmd[1:]...)
		prepareExecCommand(localCmd)
		localCmd.Dir = workspaceDir
		localCmd.Env = append([]string(nil), os.Environ()...)
		for k, v := range env {
			localCmd.Env = append(localCmd.Env, fmt.Sprintf("%s=%s", k, v))
		}
		stdoutFiles, stderrFiles := openLogFiles(workspaceDir, logDir)
		defer closeLogFiles(stdoutFiles)
		defer closeLogFiles(stderrFiles)
		stdout, err := localCmd.StdoutPipe()
		if err != nil {
			_ = w.sendError(streamID, "EXEC_STDOUT_PIPE_FAILED", err.Error(), "")
			if rs.done.CompareAndSwap(false, true) {
				_ = w.sendCompleted(streamID, false, 3, "")
			}
			return
		}
		stderr, err := localCmd.StderrPipe()
		if err != nil {
			_ = w.sendError(streamID, "EXEC_STDERR_PIPE_FAILED", err.Error(), "")
			if rs.done.CompareAndSwap(false, true) {
				_ = w.sendCompleted(streamID, false, 3, "")
			}
			return
		}
		if err := localCmd.Start(); err != nil {
			if ctx.Err() != nil || rs.done.Load() || errors.Is(err, context.Canceled) {
				return
			}
			_ = w.sendError(streamID, "EXEC_START_FAILED", err.Error(), "")
			if rs.done.CompareAndSwap(false, true) {
				_ = w.sendCompleted(streamID, false, 3, "")
			}
			return
		}
		w.mu.Lock()
		rs.cmd = localCmd
		w.mu.Unlock()

		_ = w.sendStatus(streamID, "running", "exec")

		scan := func(r io.Reader, isStderr bool) {
			s := bufio.NewScanner(r)
			s.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
			for s.Scan() {
				line := s.Text()
				if isStderr {
					redacted := redactSensitive(line)
					writeToLogFiles(stderrFiles, redacted+"\n")
					_ = w.sendError(streamID, "STDERR", redacted, "")
					continue
				}
				writeToLogFiles(stdoutFiles, line+"\n")
				_ = w.sendAssistantDelta(streamID, line+"\n")
			}
			if err := s.Err(); err != nil {
				_ = w.sendError(streamID, "STDERR", fmt.Sprintf("scan failed: %v", err), "")
			}
		}
		var scanWG sync.WaitGroup
		scanWG.Add(2)
		go func() {
			defer scanWG.Done()
			scan(stdout, false)
		}()
		go func() {
			defer scanWG.Done()
			scan(stderr, true)
		}()

		err = localCmd.Wait()
		scanWG.Wait()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return
		}
		exitCode := 0
		if localCmd.ProcessState != nil {
			exitCode = localCmd.ProcessState.ExitCode()
		}
		if err != nil && exitCode == 0 {
			exitCode = 1
		}
		if rs.done.CompareAndSwap(false, true) {
			success := exitCode == 0
			_ = w.sendCompleted(streamID, success, int32(exitCode), "")
		}
		return
	}

	if runtimeCfg.Image == "" {
		_ = w.sendError(streamID, "RUNTIME_IMAGE_EMPTY", fmt.Sprintf("runtime=%s", runtimeKey), "")
		if rs.done.CompareAndSwap(false, true) {
			_ = w.sendCompleted(streamID, false, 2, "")
		}
		return
	}

	pol := req.GetPolicy()
	if pol != nil && pol.Network == runtimev1.NetworkPolicy_NETWORK_POLICY_ALLOWLIST {
		cfg := w.getConfig()
		if len(cfg.NetworkAllowlist) == 0 {
			_ = w.sendError(streamID, "NETWORK_ALLOWLIST_EMPTY", "no allowlist rules configured", "")
			if rs.done.CompareAndSwap(false, true) {
				_ = w.sendCompleted(streamID, false, 2, "")
			}
			return
		}
		if err := ValidateNetworkAllowlist(cfg.NetworkAllowlist); err != nil {
			_ = w.sendError(streamID, "NETWORK_ALLOWLIST_INVALID", err.Error(), "")
			if rs.done.CompareAndSwap(false, true) {
				_ = w.sendCompleted(streamID, false, 2, "")
			}
			return
		}
		policyImage := strings.TrimSpace(cfg.NetworkPolicyImage)
		if policyImage == "" {
			policyImage = "nano-net-policy-runtime:local"
		}
		netName := containerName + "-allow"
		if err := DockerNetworkCreateInternal(ctx, netName); err != nil {
			_ = w.sendError(streamID, "DOCKER_NETWORK_CREATE_FAILED", err.Error(), "")
			if rs.done.CompareAndSwap(false, true) {
				_ = w.sendCompleted(streamID, false, 3, "")
			}
			return
		}
		w.mu.Lock()
		rs.netName = netName
		w.mu.Unlock()

		allowlistHostPath := filepath.Join(workspaceDir, ".nano-allowlist.json")
		allowlistMountPath := allowlistHostPath
		if cfg.HostWorkspaceRoot != "" {
			if rel, relErr := filepath.Rel(cfg.WorkspaceRoot, workspaceDir); relErr == nil {
				allowlistMountPath = filepath.Join(cfg.HostWorkspaceRoot, rel, ".nano-allowlist.json")
			} else {
				w.logger.Warnf("failed to resolve host path for allowlist: %v", relErr)
			}
		}
		b, err := json.Marshal(cfg.NetworkAllowlist)
		if err != nil {
			_ = w.sendError(streamID, "NETWORK_ALLOWLIST_INVALID", err.Error(), "")
			if rs.done.CompareAndSwap(false, true) {
				_ = w.sendCompleted(streamID, false, 2, "")
			}
			return
		}
		if err := os.WriteFile(allowlistHostPath, b, 0o644); err != nil {
			_ = w.sendError(streamID, "WORKSPACE_WRITE_FAILED", err.Error(), "")
			if rs.done.CompareAndSwap(false, true) {
				_ = w.sendCompleted(streamID, false, 1, "")
			}
			return
		}

		proxyName := containerName + "-proxy"
		proxyAlias := "proxy"
		proxyProc, err := DockerRun(ctx, DockerRunSpec{
			Image:   policyImage,
			Name:    proxyName,
			Detach:  true,
			Remove:  false,
			Mounts:  map[string]string{allowlistMountPath: "/etc/nano/allowlist.json"},
			Command: []string{"-listen", ":3128", "-allowlist", "/etc/nano/allowlist.json"},
			ExtraArgs: []string{
				"--network", netName,
				"--network-alias", proxyAlias,
			},
		})
		w.mu.Lock()
		rs.netProc = proxyProc
		w.mu.Unlock()
		if err != nil || proxyProc == nil {
			msg := "docker run returned nil"
			if err != nil {
				msg = err.Error()
			}
			_ = DockerNetworkRemove(context.Background(), netName)
			_ = w.sendError(streamID, "DOCKER_NET_POLICY_FAILED", msg, "")
			if rs.done.CompareAndSwap(false, true) {
				_ = w.sendCompleted(streamID, false, 3, "")
			}
			return
		}
		if err := DockerNetworkConnect(ctx, "bridge", proxyName); err != nil {
			_ = DockerRemove(context.Background(), proxyName)
			_ = DockerNetworkRemove(context.Background(), netName)
			_ = w.sendError(streamID, "DOCKER_NET_POLICY_FAILED", err.Error(), "")
			if rs.done.CompareAndSwap(false, true) {
				_ = w.sendCompleted(streamID, false, 3, "")
			}
			return
		}

		proxyURL := fmt.Sprintf("http://%s:3128", proxyAlias)
		env["HTTP_PROXY"] = proxyURL
		env["HTTPS_PROXY"] = proxyURL
		env["http_proxy"] = proxyURL
		env["https_proxy"] = proxyURL
		env["NO_PROXY"] = "localhost,127.0.0.1"
		env["no_proxy"] = "localhost,127.0.0.1"

		extraArgs := DockerExtraArgsFromPolicy(pol)
		extraArgs = append(DockerRuntimeArgs(cfg.ContainerRuntime), extraArgs...)
		extraArgs = append(extraArgs, "--network", netName)

		proc, err := DockerRun(ctx, DockerRunSpec{
			Image:     runtimeCfg.Image,
			Name:      containerName,
			Workdir:   "/workspace",
			Mounts:    mounts,
			Env:       env,
			Command:   cmd,
			Detach:    true,
			Remove:    false,
			ExtraArgs: extraArgs,
		})
		w.mu.Lock()
		rs.proc = proc
		w.mu.Unlock()
		if err != nil || proc == nil {
			if ctx.Err() != nil || rs.done.Load() || errors.Is(err, context.Canceled) {
				return
			}
			msg := "docker run returned nil"
			if err != nil {
				msg = err.Error()
			}
			msg = ContainerRuntimeErrorHint(msg, cfg.ContainerRuntime)
			_ = DockerRemove(context.Background(), proxyName)
			_ = DockerNetworkRemove(context.Background(), netName)
			_ = w.sendError(streamID, "DOCKER_RUN_FAILED", msg, "")
			if rs.done.CompareAndSwap(false, true) {
				_ = w.sendCompleted(streamID, false, 3, "")
			}
			return
		}

		_ = w.sendStatus(streamID, "running", containerName)

		policyStdoutFiles, policyStderrFiles := openLogFiles(workspaceDir, logDir)
		defer closeLogFiles(policyStdoutFiles)
		defer closeLogFiles(policyStderrFiles)
		w.trackDockerLogs(rs, ctx, containerName, func(isStderr bool, line string) {
			if isStderr {
				writeToLogFiles(policyStderrFiles, redactSensitive(line)+"\n")
				_ = w.sendError(streamID, "STDERR", redactSensitive(line), "")
				return
			}
			writeToLogFiles(policyStdoutFiles, line+"\n")
			_ = w.sendAssistantDelta(streamID, line+"\n")
		})

		exitCode, err := DockerWait(ctx, containerName)
		if err != nil {
			if ctx.Err() != nil || rs.done.Load() || errors.Is(err, context.Canceled) {
				return
			}
			_ = DockerRemove(context.Background(), proxyName)
			_ = DockerNetworkRemove(context.Background(), netName)
			_ = w.sendError(streamID, "DOCKER_WAIT_FAILED", err.Error(), "")
			if rs.done.CompareAndSwap(false, true) {
				_ = w.sendCompleted(streamID, false, 4, "")
			}
			return
		}
		_ = DockerRemove(context.Background(), containerName)
		if proxyProc != nil {
			_ = DockerRemove(context.Background(), proxyName)
		}
		_ = DockerNetworkRemove(context.Background(), netName)
		if rs.done.CompareAndSwap(false, true) {
			success := exitCode == 0
			_ = w.sendCompleted(streamID, success, int32(exitCode), "")
		}
		return
	}

	extraArgs := DockerExtraArgsFromPolicy(pol)
	extraArgs = append(DockerRuntimeArgs(cfg.ContainerRuntime), extraArgs...)

	proc, err := DockerRun(ctx, DockerRunSpec{
		Image:     runtimeCfg.Image,
		Name:      containerName,
		Workdir:   "/workspace",
		Mounts:    mounts,
		Env:       env,
		Command:   cmd,
		Detach:    true,
		Remove:    false,
		ExtraArgs: extraArgs,
	})
	w.mu.Lock()
	rs.proc = proc
	w.mu.Unlock()
	if err != nil || proc == nil {
		if ctx.Err() != nil || rs.done.Load() || errors.Is(err, context.Canceled) {
			return
		}
		msg := "docker run returned nil"
		if err != nil {
			msg = err.Error()
		}
		msg = ContainerRuntimeErrorHint(msg, cfg.ContainerRuntime)
		_ = w.sendError(streamID, "DOCKER_RUN_FAILED", msg, "")
		if rs.done.CompareAndSwap(false, true) {
			_ = w.sendCompleted(streamID, false, 3, "")
		}
		return
	}

	_ = w.sendStatus(streamID, "running", containerName)

	stdoutLogFiles, stderrLogFiles := openLogFiles(workspaceDir, logDir)
	defer closeLogFiles(stdoutLogFiles)
	defer closeLogFiles(stderrLogFiles)
	w.trackDockerLogs(rs, ctx, containerName, func(isStderr bool, line string) {
		if isStderr {
			writeToLogFiles(stderrLogFiles, redactSensitive(line)+"\n")
			_ = w.sendError(streamID, "STDERR", redactSensitive(line), "")
			return
		}
		writeToLogFiles(stdoutLogFiles, line+"\n")
		_ = w.sendAssistantDelta(streamID, line+"\n")
	})

	exitCode, err := DockerWait(ctx, containerName)
	if err != nil {
		if ctx.Err() != nil || rs.done.Load() || errors.Is(err, context.Canceled) {
			return
		}
		_ = w.sendError(streamID, "DOCKER_WAIT_FAILED", err.Error(), "")
		if rs.done.CompareAndSwap(false, true) {
			_ = w.sendCompleted(streamID, false, 4, "")
		}
		return
	}
	_ = DockerRemove(context.Background(), containerName)
	if rs.done.CompareAndSwap(false, true) {
		success := exitCode == 0
		_ = w.sendCompleted(streamID, success, int32(exitCode), "")
	}
}

func (w *Worker) sendStatus(streamID string, status string, detail string) error {
	w.logger.WithFields(logrus.Fields{
		"stream_id": streamID,
		"status":    status,
		"detail":    detail,
	}).Info("run status")
	return w.sendRunEvent(streamID, &runtimev1.RunEvent{
		Kind:    runtimev1.EventKind_EVENT_KIND_STATUS,
		Payload: &runtimev1.RunEvent_Status{Status: &runtimev1.StatusEvent{Status: status, Detail: detail}},
	})
}

func (w *Worker) sendAssistantDelta(streamID string, text string) error {
	return w.sendRunEvent(streamID, &runtimev1.RunEvent{
		Kind:    runtimev1.EventKind_EVENT_KIND_ASSISTANT_DELTA,
		Payload: &runtimev1.RunEvent_AssistantDelta{AssistantDelta: &runtimev1.AssistantDeltaEvent{Text: text}},
	})
}

func (w *Worker) sendCompleted(streamID string, success bool, exitCode int32, statsJSON string) error {
	w.logger.WithFields(logrus.Fields{
		"stream_id": streamID,
		"success":   success,
		"exit_code": exitCode,
	}).Info("run completed")
	return w.sendRunEvent(streamID, &runtimev1.RunEvent{
		Kind: runtimev1.EventKind_EVENT_KIND_COMPLETED,
		Payload: &runtimev1.RunEvent_Completed{Completed: &runtimev1.CompletedEvent{
			Success:   success,
			ExitCode:  exitCode,
			StatsJson: statsJSON,
		}},
	})
}

func (w *Worker) sendError(streamID string, code string, message string, detailsJSON string) error {
	fields := logrus.Fields{
		"stream_id": streamID,
		"code":      code,
		"message":   message,
	}
	if code == "STDERR" {
		w.logger.WithFields(fields).Info("run stderr")
		// For standard error output from the agent, we don't send it as an EVENT_KIND_ERROR
		// since it's just regular informational logs from the agent process.
		// Sending it as EVENT_KIND_ERROR would cause the gateway/client to treat it as a task failure.
		return nil
	}

	w.logger.WithFields(fields).Error("run error")
	return w.sendRunEvent(streamID, &runtimev1.RunEvent{
		Kind: runtimev1.EventKind_EVENT_KIND_ERROR,
		Payload: &runtimev1.RunEvent_Error{Error: &runtimev1.Error{
			Code:        code,
			Message:     message,
			DetailsJson: detailsJSON,
		}},
	})
}

func (w *Worker) sendRunEvent(streamID string, evt *runtimev1.RunEvent) error {
	cfg := w.getConfig()
	return w.writeEnvelope(&runtimev1.Envelope{
		ProtocolVersion: "1.0",
		WorkerId:        cfg.WorkerID,
		StreamId:        streamID,
		Seq:             w.nextSeq(),
		Message:         &runtimev1.Envelope_RunEvent{RunEvent: evt},
	})
}

func (w *Worker) writeEnvelope(env *runtimev1.Envelope) error {
	data, err := proto.Marshal(env)
	if err != nil {
		return err
	}
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	return w.conn.WriteMessage(websocket.BinaryMessage, data)
}

func (w *Worker) readEnvelope() (*runtimev1.Envelope, error) {
	msgType, data, err := w.conn.ReadMessage()
	if err != nil {
		return nil, err
	}
	if msgType != websocket.BinaryMessage {
		return nil, fmt.Errorf("unexpected websocket message type: %d", msgType)
	}
	var env runtimev1.Envelope
	if err := proto.Unmarshal(data, &env); err != nil {
		return nil, err
	}
	return &env, nil
}
