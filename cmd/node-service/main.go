package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/anton-kapelyushok/orca-blocks-clean/pkg/storage"
	"github.com/anton-kapelyushok/orca-blocks-clean/pkg/vhostblk"
	"github.com/creack/pty"
)

type app struct {
	backend             *storage.Backend
	commitBatchChunks   int
	kvmDevice           string
	requireKVM          bool
	firecrackerBin      string
	firecrackerKernel   string
	orcaInitPath        string
	firecrackerWorkDir  string
	firecrackerTimeout  time.Duration
	firecrackerNetwork  bool
	firecrackerGuestDNS string
	ttyMu               sync.Mutex
	ttySessions         map[string]*firecrackerTTYSession
	vhostMu             sync.Mutex
	vhostStats          map[string]vhostblk.Stats
}

type firecrackerRunRequest struct {
	Mode             string
	Payload          string
	VCPUCount        int
	MemoryMiB        int
	ImageEnv         []string
	ImageWorkingDir  string
	ImageUser        string
	RequestStartedAt time.Time
	CommitAfterRun   *bool
}

type firecrackerTTYSession struct {
	sessionID string
	process   *firecrackerProcess
	stopFn    func() (storage.Snapshot, commitStats, error)
	timingsFn func() string
	mu        sync.Mutex
	stopped   bool
}

type commitStats struct {
	DirtyChunks   int              `json:"dirty_chunks"`
	DoneChunks    int              `json:"done_chunks"`
	Uploaded      int              `json:"uploaded"`
	Skipped       int              `json:"skipped"`
	Bytes         int64            `json:"bytes"`
	ManifestItems int              `json:"manifest_items"`
	Phase         string           `json:"phase"`
	PhaseTimings  map[string]int64 `json:"phase_timings,omitempty"`
	SnapshotID    string           `json:"snapshot_id,omitempty"`
	ManifestKey   string           `json:"manifest_key,omitempty"`
}

type firecrackerNetwork struct {
	TapName   string
	HostCIDR  string
	GuestCIDR string
	GatewayIP string
	GuestIP   string
	GuestMAC  string
	DNS       string
}

type storageVhostDevice struct {
	backend   *storage.Backend
	sessionID string
	size      uint64
}

func (d storageVhostDevice) Size() uint64 {
	return d.size
}

func (d storageVhostDevice) ReadAt(ctx context.Context, dst []byte, offset uint64) (int, error) {
	data, err := d.backend.Read(ctx, d.sessionID, int64(offset), int64(len(dst)))
	if err != nil {
		return 0, err
	}
	copy(dst, data)
	return len(data), nil
}

func (d storageVhostDevice) WriteAt(ctx context.Context, src []byte, offset uint64) (int, error) {
	if err := d.backend.Write(ctx, d.sessionID, int64(offset), src); err != nil {
		return 0, err
	}
	return len(src), nil
}

func (d storageVhostDevice) Flush(_ context.Context) error {
	return d.backend.FlushDirty(d.sessionID)
}

type firecrackerStepTiming struct {
	Name       string `json:"name"`
	StartedAt  string `json:"started_at"`
	DurationMS int64  `json:"duration_ms"`
	Status     string `json:"status"`
	Error      string `json:"error,omitempty"`
}

func main() {
	ctx := context.Background()
	nodeID := getenv("NODE_ID", "node-1")

	repo, err := storage.NewPostgresRepo(ctx, mustenv("DATABASE_URL"))
	must(err)
	defer repo.Close()
	must(repo.Init(ctx))

	store, err := storage.NewS3Store(ctx,
		getenv("S3_ENDPOINT", "http://localhost:9000"),
		getenv("S3_REGION", "us-east-1"),
		getenv("S3_ACCESS_KEY", "minioadmin"),
		getenv("S3_SECRET_KEY", "minioadmin"),
		getenv("S3_BUCKET", "orca-blocks"),
	)
	must(err)

	cacheMax, err := strconv.ParseInt(getenv("CACHE_MAX_BYTES", "536870912"), 10, 64)
	must(err)
	cacheMemoryMax, err := strconv.ParseInt(getenv("CACHE_MEMORY_MAX_BYTES", "134217728"), 10, 64)
	must(err)
	cache, err := storage.NewLocalCacheWithMemory(getenv("CACHE_DIR", "/cache"), cacheMax, cacheMemoryMax)
	must(err)

	a := &app{
		backend:             storage.NewBackend(nodeID, repo, store, cache),
		commitBatchChunks:   int(mustInt64(getenv("COMMIT_BATCH_CHUNKS", "16"))),
		kvmDevice:           getenv("KVM_DEVICE", "/dev/kvm"),
		requireKVM:          getenv("REQUIRE_KVM", "false") == "true",
		firecrackerBin:      getenv("FIRECRACKER_BIN", "/firecracker-assets/firecracker"),
		firecrackerKernel:   getenv("FIRECRACKER_KERNEL", "/firecracker-assets/vmlinux"),
		orcaInitPath:        getenv("ORCA_INIT_BIN", "/orca-init"),
		firecrackerWorkDir:  getenv("FIRECRACKER_WORK_DIR", "/tmp/orca-firecracker"),
		firecrackerTimeout:  time.Duration(mustInt64(getenv("FIRECRACKER_TIMEOUT_SECONDS", "30"))) * time.Second,
		firecrackerNetwork:  getenv("FIRECRACKER_NETWORK", "true") == "true",
		firecrackerGuestDNS: getenv("FIRECRACKER_GUEST_DNS", "1.1.1.1"),
		ttySessions:         map[string]*firecrackerTTYSession{},
		vhostStats:          map[string]vhostblk.Stats{},
	}
	if err := a.preflightKVM(); err != nil {
		if a.requireKVM {
			log.Fatal(err)
		}
		log.Printf("KVM preflight warning: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"ok": "true", "node_id": nodeID})
	})
	mux.HandleFunc("POST /volumes/create", a.createVolume)
	mux.HandleFunc("POST /sessions/start", a.startSession)
	mux.HandleFunc("GET /sessions/{id}/read", a.read)
	mux.HandleFunc("PUT /sessions/{id}/write", a.write)
	mux.HandleFunc("POST /sessions/{id}/commit", a.commit)
	mux.HandleFunc("POST /sessions/{id}/stop", a.stop)
	mux.HandleFunc("GET /sessions/{id}/stats", a.stats)
	mux.HandleFunc("GET /sessions/{id}/vhost-stats", a.vhostStatsHandler)
	mux.HandleFunc("GET /sessions/{id}/tty/output", a.ttyOutput)
	mux.HandleFunc("POST /sessions/{id}/tty/input", a.ttyInput)
	mux.HandleFunc("POST /sessions/{id}/tty/stop", a.ttyStop)

	addr := ":" + getenv("PORT", "8080")
	log.Printf("%s listening on %s", nodeID, addr)
	must(http.ListenAndServe(addr, logRequests(mux)))
}

func (a *app) createVolume(w http.ResponseWriter, r *http.Request) {
	var req struct {
		VolumeID  string `json:"volume_id"`
		SizeBytes int64  `json:"size_bytes"`
		ChunkSize int64  `json:"chunk_size"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	volume, err := a.backend.CreateVolume(r.Context(), req.VolumeID, req.SizeBytes, req.ChunkSize)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, volume)
}

func (a *app) startSession(w http.ResponseWriter, r *http.Request) {
	requestStartedAt := time.Now()
	var req struct {
		Runtime            string   `json:"runtime"`
		VolumeID           string   `json:"volume_id"`
		Frontend           string   `json:"frontend"`
		FirecrackerMode    string   `json:"firecracker_mode"`
		FirecrackerPayload string   `json:"firecracker_payload"`
		VCPUCount          int      `json:"cpu_count"`
		MemoryMiB          int      `json:"memory_mib"`
		ImageEnv           []string `json:"image_env"`
		ImageWorkingDir    string   `json:"image_working_dir"`
		ImageUser          string   `json:"image_user"`
		CommitAfterRun     *bool    `json:"commit_after_run"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	session, err := a.backend.StartSession(r.Context(), req.VolumeID)
	if err != nil {
		writeError(w, err)
		return
	}
	resp := map[string]any{
		"session_id":       session.ID,
		"volume_id":        session.Volume.VolumeID,
		"node_id":          a.backend.NodeID,
		"base_snapshot_id": session.BaseSnapshotID,
	}
	runtime := normalizeRuntime(req.Runtime, req.Frontend)
	resp["runtime"] = runtime
	switch runtime {
	case "http-block":
	case "firecracker":
		result, err := a.runFirecrackerSession(r.Context(), session, firecrackerRunRequest{
			Mode:             req.FirecrackerMode,
			Payload:          req.FirecrackerPayload,
			VCPUCount:        req.VCPUCount,
			MemoryMiB:        req.MemoryMiB,
			ImageEnv:         req.ImageEnv,
			ImageWorkingDir:  req.ImageWorkingDir,
			ImageUser:        req.ImageUser,
			RequestStartedAt: requestStartedAt,
			CommitAfterRun:   req.CommitAfterRun,
		})
		if err != nil {
			_ = a.backend.Stop(session.ID)
			writeError(w, err)
			return
		}
		for k, v := range result {
			resp[k] = v
		}
	default:
		_ = a.backend.Stop(session.ID)
		writeError(w, fmt.Errorf("unsupported runtime %q", runtime))
		return
	}
	writeJSON(w, http.StatusCreated, resp)
}

func (a *app) read(w http.ResponseWriter, r *http.Request) {
	offset, ok := queryInt(w, r, "offset")
	if !ok {
		return
	}
	length, ok := queryInt(w, r, "length")
	if !ok {
		return
	}
	data, err := a.backend.Read(r.Context(), r.PathValue("id"), offset, length)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = w.Write(data)
}

func (a *app) write(w http.ResponseWriter, r *http.Request) {
	offset, ok := queryInt(w, r, "offset")
	if !ok {
		return
	}
	defer r.Body.Close()
	data, err := readLimited(r, 64*1024*1024)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := a.backend.Write(r.Context(), r.PathValue("id"), offset, data); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"written": len(data)})
}

func (a *app) commit(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("id")
	snapshot, err := a.backend.Commit(r.Context(), sessionID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, snapshot)
}

func (a *app) stop(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("id")
	if err := a.backend.Stop(sessionID); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"stopped": sessionID})
}

func (a *app) stats(w http.ResponseWriter, r *http.Request) {
	stats, err := a.backend.Stats(r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, stats)
}

func (a *app) runFirecrackerSession(ctx context.Context, session *storage.Session, req firecrackerRunRequest) (map[string]any, error) {
	timings := []firecrackerStepTiming{}
	record := func(name string, started time.Time, err error) {
		timing := firecrackerStepTiming{
			Name:       name,
			StartedAt:  started.UTC().Format(time.RFC3339Nano),
			DurationMS: time.Since(started).Milliseconds(),
			Status:     "ok",
		}
		if err != nil {
			timing.Status = "error"
			timing.Error = err.Error()
		}
		timings = append(timings, timing)
	}
	recordStatus := func(name string, started time.Time, ended time.Time, status string, err error) {
		timing := firecrackerStepTiming{
			Name:       name,
			StartedAt:  started.UTC().Format(time.RFC3339Nano),
			DurationMS: ended.Sub(started).Milliseconds(),
			Status:     status,
		}
		if err != nil {
			timing.Error = err.Error()
		}
		timings = append(timings, timing)
	}
	writeTimings := func(path string) {
		raw, err := json.MarshalIndent(timings, "", "  ")
		if err != nil {
			log.Printf("marshal firecracker timings failed: %v", err)
			return
		}
		if err := os.WriteFile(path, raw, 0o644); err != nil {
			log.Printf("write firecracker timings failed: %v", err)
		}
	}
	mode := req.Mode
	if mode == "" {
		mode = "image-rootfs-run"
	}
	if mode != "image-rootfs-run" && mode != "image-rootfs-tty" {
		return nil, fmt.Errorf("unsupported firecracker_mode %q", mode)
	}
	payload := req.Payload
	if payload == "" {
		payload = "cat /etc/orca-image-ref"
	}
	vcpuCount := req.VCPUCount
	if vcpuCount <= 0 {
		vcpuCount = 1
	}
	memoryMiB := req.MemoryMiB
	if memoryMiB <= 0 {
		memoryMiB = 128
	}
	commitAfterRun := mode == "image-rootfs-run"
	if req.CommitAfterRun != nil {
		commitAfterRun = *req.CommitAfterRun
	}
	started := time.Now()
	if err := a.preflightFirecracker(); err != nil {
		record("preflight_firecracker", started, err)
		return nil, err
	}
	record("preflight_firecracker", started, nil)
	workDir := filepath.Join(a.firecrackerWorkDir, session.ID)
	socketPath := filepath.Join(workDir, "firecracker.sock")
	vhostSocketPath := filepath.Join(workDir, "rootfs-vhost-user-blk.sock")
	vhostStatsPath := filepath.Join(workDir, "vhost-user-blk-stats.json")
	configPath := filepath.Join(workDir, "firecracker.json")
	logPath := filepath.Join(workDir, "firecracker.log")
	serialPath := filepath.Join(workDir, "serial.log")
	timingsPath := filepath.Join(workDir, "timings.json")
	var fcNet *firecrackerNetwork
	var stopVhost func()
	detached := false
	detach := func() {
		if detached {
			return
		}
		if stopVhost != nil {
			started := time.Now()
			stopVhost()
			record("stop_vhost_user_blk", started, nil)
			stopVhost = nil
		}
		if fcNet != nil {
			started := time.Now()
			err := cleanupFirecrackerNetwork(*fcNet)
			record("cleanup_firecracker_network", started, err)
		}
		detached = true
	}
	cleanupOnReturn := true
	defer func() {
		if cleanupOnReturn {
			detach()
			writeTimings(timingsPath)
		}
	}()

	started = time.Now()
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		record("prepare_workdir", started, err)
		return nil, err
	}
	record("prepare_workdir", started, nil)

	rootfsReadOnly := false
	if a.firecrackerNetwork {
		started = time.Now()
		network, err := setupFirecrackerNetwork(session.ID, a.firecrackerGuestDNS)
		record("setup_firecracker_network", started, err)
		if err != nil {
			return nil, err
		}
		fcNet = &network
	}
	bootArgs := imageRootFSBootArgs(payload, rootfsReadOnly, mode == "image-rootfs-tty", req.ImageWorkingDir, req.ImageEnv, req.ImageUser, fcNet)
	successMarker := "orca-init: image-rootfs ok"
	if mode == "image-rootfs-tty" {
		successMarker = "orca-init: tty ready"
	}
	started = time.Now()
	vhostCtx := ctx
	if mode == "image-rootfs-tty" {
		vhostCtx = context.Background()
	}
	stop, _, err := a.startVhostUserBlockDevice(vhostCtx, session, vhostSocketPath, vhostStatsPath, rootfsReadOnly)
	if err != nil {
		record("start_vhost_user_blk", started, err)
		return nil, err
	}
	stopVhost = stop
	record("start_vhost_user_blk", started, nil)
	started = time.Now()
	if err := writeFirecrackerConfig(configPath, a.firecrackerKernel, vhostSocketPath, rootfsReadOnly, logPath, bootArgs, vcpuCount, memoryMiB, fcNet); err != nil {
		record("write_firecracker_config", started, err)
		return nil, err
	}
	record("write_firecracker_config", started, nil)

	var runCtx context.Context
	var cancel context.CancelFunc
	if mode == "image-rootfs-tty" {
		runCtx, cancel = context.WithCancel(context.Background())
	} else {
		runCtx, cancel = context.WithTimeout(ctx, a.firecrackerTimeout)
		defer cancel()
	}
	log.Printf("running firecracker session=%s mode=%s vhost_socket=%s", session.ID, mode, vhostSocketPath)
	cmd := exec.CommandContext(runCtx, a.firecrackerBin, "--api-sock", socketPath, "--config-file", configPath)
	started = time.Now()
	run, err := startFirecrackerProcess(cmd, serialPath, successMarker)
	if err != nil {
		record("run_firecracker", started, err)
		return nil, err
	}
	if err := run.waitForMarkerOrExit(runCtx); err != nil {
		serial := run.output()
		record("run_firecracker", started, err)
		run.stop()
		return nil, fmt.Errorf("%w: %s", err, tail(serial, 4096))
	}
	record("run_firecracker", started, nil)
	if firstOutputAt, ok := run.firstUserOutputAt(); ok && !req.RequestStartedAt.IsZero() {
		recordStatus("request_to_first_user_output", req.RequestStartedAt, firstOutputAt, "ok", nil)
	} else if !req.RequestStartedAt.IsZero() {
		recordStatus("request_to_first_user_output", req.RequestStartedAt, time.Now(), "not_observed", nil)
	}
	if mode == "image-rootfs-tty" {
		cleanupOnReturn = false
		ttySession := &firecrackerTTYSession{
			sessionID: session.ID,
			process:   run,
			timingsFn: func() string {
				return timingsJSON(timings)
			},
		}
		ttySession.stopFn = func() (storage.Snapshot, commitStats, error) {
			_ = run.writeInput("sync\nexit\n")
			if err := run.waitTimeout(3 * time.Second); err != nil {
				run.stop()
			}
			cancel()
			started := time.Now()
			if err := runCommand("sync"); err != nil {
				record("sync_host", started, err)
				writeTimings(timingsPath)
				return storage.Snapshot{}, commitStats{}, err
			}
			record("sync_host", started, nil)
			started = time.Now()
			if err := a.backend.FlushDirty(session.ID); err != nil {
				record("flush_vhost_dirty", started, err)
				writeTimings(timingsPath)
				return storage.Snapshot{}, commitStats{}, err
			}
			record("flush_vhost_dirty", started, nil)
			detach()
			started = time.Now()
			snapshot, stats, err := a.commitWithStats(context.Background(), session.ID)
			record("commit_snapshot", started, err)
			writeTimings(timingsPath)
			return snapshot, stats, err
		}
		a.ttyMu.Lock()
		a.ttySessions[session.ID] = ttySession
		a.ttyMu.Unlock()
		resp := map[string]any{
			"firecracker_mode":      mode,
			"firecracker_device":    vhostSocketPath,
			"vhost_user_blk_socket": vhostSocketPath,
			"firecracker_output":    orcaInitLines(run.output()),
			"firecracker_work_dir":  workDir,
			"cpu_count":             strconv.Itoa(vcpuCount),
			"memory_mib":            strconv.Itoa(memoryMiB),
			"tty":                   "true",
		}
		resp["firecracker_timings"] = timingsJSON(timings)
		resp["storage_stats"] = a.sessionStatsMap(session.ID)
		writeTimings(timingsPath)
		return resp, nil
	}
	if err := run.wait(); err != nil {
		serial := run.output()
		record("wait_firecracker_exit", started, err)
		return nil, fmt.Errorf("firecracker failed after guest success: %w: %s", err, tail(serial, 4096))
	}
	serial := run.output()
	if commitAfterRun {
		started = time.Now()
		if err := runCommand("sync"); err != nil {
			record("sync_host", started, err)
			return nil, err
		}
		record("sync_host", started, nil)
		started = time.Now()
		if err := a.backend.FlushDirty(session.ID); err != nil {
			record("flush_vhost_dirty", started, err)
			return nil, err
		}
		record("flush_vhost_dirty", started, nil)
	}

	resp := map[string]any{
		"firecracker_mode":      mode,
		"firecracker_device":    vhostSocketPath,
		"vhost_user_blk_socket": vhostSocketPath,
		"firecracker_output":    orcaInitLines(serial),
		"firecracker_work_dir":  workDir,
		"cpu_count":             strconv.Itoa(vcpuCount),
		"memory_mib":            strconv.Itoa(memoryMiB),
	}
	resp["storage_stats"] = a.sessionStatsMap(session.ID)
	detach()
	resp["vhost_user_blk_stats"] = readJSONFileMap(vhostStatsPath)
	resp["firecracker_timings"] = timingsJSON(timings)
	if commitAfterRun {
		started = time.Now()
		snapshot, stats, err := a.commitWithStats(ctx, session.ID)
		if err != nil {
			record("commit_snapshot", started, err)
			resp["firecracker_timings"] = timingsJSON(timings)
			resp["commit_stats"] = stats
			return nil, err
		}
		record("commit_snapshot", started, nil)
		resp["snapshot_id"] = snapshot.SnapshotID
		resp["manifest_key"] = snapshot.ManifestKey
		resp["commit_stats"] = stats
		resp["storage_stats_after_commit"] = a.sessionStatsMap(session.ID)
		resp["firecracker_timings"] = timingsJSON(timings)
	}
	return resp, nil
}

func (a *app) sessionStatsMap(sessionID string) map[string]any {
	stats, err := a.backend.Stats(sessionID)
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	return jsonMap(stats)
}

func readJSONFileMap(path string) map[string]any {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return map[string]any{"error": err.Error()}
	}
	return out
}

func (a *app) commitWithStats(ctx context.Context, sessionID string) (storage.Snapshot, commitStats, error) {
	stats := commitStats{}
	snapshot, err := a.backend.CommitWithOptions(ctx, sessionID, storage.CommitOptions{
		UploadBatchChunks: a.commitBatchChunks,
		OnProgress: func(p storage.CommitProgress) {
			stats = commitStats{
				DirtyChunks:   p.TotalChunks,
				DoneChunks:    p.DoneChunks,
				Uploaded:      p.Uploaded,
				Skipped:       p.Skipped,
				Bytes:         p.Bytes,
				ManifestItems: p.ManifestItems,
				Phase:         p.Phase,
				PhaseTimings:  p.PhaseTimings,
				SnapshotID:    p.SnapshotID,
				ManifestKey:   p.ManifestKey,
			}
		},
	})
	return snapshot, stats, err
}

func jsonMap(v any) map[string]any {
	raw, err := json.Marshal(v)
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return map[string]any{"error": err.Error()}
	}
	return out
}

type firecrackerProcess struct {
	cmd                *exec.Cmd
	stdin              io.WriteCloser
	marker             string
	markerCh           chan struct{}
	doneCh             chan struct{}
	doneErr            error
	closeFile          func()
	markerOnce         sync.Once
	stopOnce           sync.Once
	userOutputOnce     sync.Once
	mu                 sync.Mutex
	outputBuf          bytes.Buffer
	firstUserOutput    time.Time
	hasFirstUserOutput bool
}

func startFirecrackerProcess(cmd *exec.Cmd, serialPath, marker string) (*firecrackerProcess, error) {
	serialFile, err := os.OpenFile(serialPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	ttyFile, err := pty.Start(cmd)
	if err != nil {
		_ = serialFile.Close()
		return nil, err
	}
	p := &firecrackerProcess{
		cmd:      cmd,
		stdin:    ttyFile,
		marker:   marker,
		markerCh: make(chan struct{}),
		doneCh:   make(chan struct{}),
		closeFile: func() {
			_ = ttyFile.Close()
			_ = serialFile.Close()
		},
	}
	collect := func(r io.Reader) {
		buf := make([]byte, 4096)
		var pendingLine strings.Builder
		capturingLegacyUserOutput := false
		for {
			n, err := r.Read(buf)
			if n > 0 {
				chunk := string(buf[:n])
				p.appendOutput(serialFile, chunk)
				p.signalMarkerIfOutputContainsMarker()
				pendingLine.WriteString(chunk)
				for {
					lineBuf := pendingLine.String()
					idx := strings.IndexByte(lineBuf, '\n')
					if idx < 0 {
						break
					}
					line := lineBuf[:idx+1]
					pendingLine.Reset()
					pendingLine.WriteString(lineBuf[idx+1:])
					userOutput := isUserOutputLine(line, capturingLegacyUserOutput)
					switch {
					case strings.Contains(line, "orca-init: started image-rootfs command="):
						capturingLegacyUserOutput = true
					case strings.Contains(line, "orca-init: command ok") || strings.Contains(line, "orca-init: command failed"):
						capturingLegacyUserOutput = false
					}
					if userOutput {
						p.signalUserOutput(time.Now())
					}
				}
			}
			if err != nil {
				return
			}
		}
	}
	go collect(ttyFile)
	go func() {
		err := cmd.Wait()
		p.signalMarkerIfOutputContainsMarker()
		_ = serialFile.Sync()
		_ = serialFile.Close()
		p.mu.Lock()
		p.doneErr = err
		p.mu.Unlock()
		close(p.doneCh)
	}()
	return p, nil
}

func (p *firecrackerProcess) appendOutput(file *os.File, line string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, _ = p.outputBuf.WriteString(line)
	_, _ = file.WriteString(line)
}

func (p *firecrackerProcess) signalMarkerIfOutputContainsMarker() {
	p.mu.Lock()
	contains := strings.Contains(p.outputBuf.String(), p.marker)
	p.mu.Unlock()
	if contains {
		p.signalMarker()
	}
}

func (p *firecrackerProcess) signalMarker() {
	p.markerOnce.Do(func() {
		close(p.markerCh)
	})
}

func (p *firecrackerProcess) signalUserOutput(at time.Time) {
	p.userOutputOnce.Do(func() {
		p.mu.Lock()
		p.firstUserOutput = at
		p.hasFirstUserOutput = true
		p.mu.Unlock()
	})
}

func isUserOutputLine(line string, capturingLegacyUserOutput bool) bool {
	if strings.Contains(line, "orca-stdout:") || strings.Contains(line, "orca-stderr:") {
		return true
	}
	return capturingLegacyUserOutput && !strings.Contains(line, "orca-init:")
}

func (p *firecrackerProcess) waitForMarkerOrExit(ctx context.Context) error {
	select {
	case <-p.markerCh:
		return nil
	case <-p.doneCh:
		err := p.err()
		if err != nil {
			return fmt.Errorf("firecracker exited before guest success marker: %w", err)
		}
		if !strings.Contains(p.output(), p.marker) {
			return fmt.Errorf("firecracker exited without guest success marker %q", p.marker)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *firecrackerProcess) wait() error {
	<-p.doneCh
	p.stopOnce.Do(p.closeFile)
	return p.err()
}

func (p *firecrackerProcess) waitTimeout(timeout time.Duration) error {
	select {
	case <-p.doneCh:
		p.stopOnce.Do(p.closeFile)
		return p.err()
	case <-time.After(timeout):
		return fmt.Errorf("timed out waiting for firecracker process")
	}
}

func (p *firecrackerProcess) stop() {
	p.stopOnce.Do(func() {
		if p.stdin != nil {
			_ = p.stdin.Close()
		}
		if p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
		<-p.doneCh
		p.closeFile()
	})
}

func (p *firecrackerProcess) err() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.doneErr
}

func (p *firecrackerProcess) output() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.outputBuf.String()
}

func (p *firecrackerProcess) outputSince(offset int) (string, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.outputBuf.String()
	if offset < 0 {
		offset = 0
	}
	if offset > len(s) {
		offset = len(s)
	}
	return s[offset:], len(s)
}

func (p *firecrackerProcess) writeInput(input string) error {
	select {
	case <-p.doneCh:
		return fmt.Errorf("firecracker process has exited")
	default:
	}
	if p.stdin == nil {
		return fmt.Errorf("firecracker stdin is not available")
	}
	_, err := io.WriteString(p.stdin, input)
	return err
}

func (p *firecrackerProcess) isDone() bool {
	select {
	case <-p.doneCh:
		return true
	default:
		return false
	}
}

func (p *firecrackerProcess) firstUserOutputAt() (time.Time, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.firstUserOutput, p.hasFirstUserOutput
}

func runCommand(name string, args ...string) error {
	log.Printf("running: %s %s", name, strings.Join(args, " "))
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s failed: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	if len(out) > 0 {
		log.Printf("%s output: %s", name, strings.TrimSpace(string(out)))
	}
	return nil
}

func (a *app) startVhostUserBlockDevice(ctx context.Context, session *storage.Session, socketPath, statsPath string, readOnly bool) (func(), <-chan error, error) {
	device := storageVhostDevice{
		backend:   a.backend,
		sessionID: session.ID,
		size:      uint64(session.Volume.SizeBytes),
	}
	vhostCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- vhostblk.Serve(vhostCtx, socketPath, device, vhostblk.Options{
			StatsPath: statsPath,
			ReadOnly:  readOnly,
			Logger:    log.Default(),
			OnStats: func(stats vhostblk.Stats) {
				a.vhostMu.Lock()
				a.vhostStats[session.ID] = stats
				a.vhostMu.Unlock()
			},
		})
		close(done)
	}()
	if err := waitForPath(socketPath, 2*time.Second); err != nil {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
		return nil, nil, err
	}
	stop := func() {
		cancel()
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, context.Canceled) {
				log.Printf("vhost-user-blk stopped with error: %v", err)
			}
		case <-time.After(2 * time.Second):
			log.Printf("timed out waiting for vhost-user-blk shutdown socket=%s", socketPath)
		}
	}
	return stop, done, nil
}

func (a *app) vhostStatsHandler(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("id")
	a.vhostMu.Lock()
	stats, ok := a.vhostStats[sessionID]
	a.vhostMu.Unlock()
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{"session_id": sessionID})
		return
	}
	writeJSON(w, http.StatusOK, stats)
}

func (a *app) getTTYSession(sessionID string) (*firecrackerTTYSession, bool) {
	a.ttyMu.Lock()
	defer a.ttyMu.Unlock()
	s, ok := a.ttySessions[sessionID]
	return s, ok
}

func (a *app) ttyOutput(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("id")
	tty, ok := a.getTTYSession(sessionID)
	if !ok {
		writeError(w, storage.ErrNotFound)
		return
	}
	offset := 0
	if raw := r.URL.Query().Get("offset"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			http.Error(w, "offset must be a non-negative integer", http.StatusBadRequest)
			return
		}
		offset = n
	}
	output, next := tty.process.outputSince(offset)
	writeJSON(w, http.StatusOK, map[string]any{
		"session_id": sessionID,
		"offset":     next,
		"output":     output,
		"done":       tty.process.isDone(),
	})
}

func (a *app) ttyInput(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("id")
	tty, ok := a.getTTYSession(sessionID)
	if !ok {
		writeError(w, storage.ErrNotFound)
		return
	}
	defer r.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
	if err != nil {
		writeError(w, err)
		return
	}
	if err := tty.process.writeInput(string(raw)); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"ok": "true"})
}

func (a *app) ttyStop(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("id")
	tty, ok := a.getTTYSession(sessionID)
	if !ok {
		writeError(w, storage.ErrNotFound)
		return
	}
	tty.mu.Lock()
	if tty.stopped {
		tty.mu.Unlock()
		http.Error(w, "tty session already stopped", http.StatusConflict)
		return
	}
	tty.stopped = true
	tty.mu.Unlock()

	snapshot, commitStats, err := tty.stopFn()
	a.ttyMu.Lock()
	delete(a.ttySessions, sessionID)
	a.ttyMu.Unlock()
	if err != nil {
		writeError(w, err)
		return
	}
	workDir := filepath.Join(a.firecrackerWorkDir, sessionID)
	storageStats := a.sessionStatsMap(sessionID)
	_ = a.backend.Stop(sessionID)
	writeJSON(w, http.StatusOK, map[string]any{
		"session_id":          sessionID,
		"snapshot_id":         snapshot.SnapshotID,
		"latest_snapshot_id":  snapshot.SnapshotID,
		"manifest_key":        snapshot.ManifestKey,
		"firecracker_output":  orcaInitLines(tty.process.output()),
		"firecracker_timings": tty.timingsFn(),
		"storage_stats":       storageStats,
		"commit_stats":        commitStats,
		"vhost_user_blk_stats": readJSONFileMap(filepath.Join(
			workDir,
			"vhost-user-blk-stats.json",
		)),
	})
}

func waitForPath(path string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if _, err := os.Stat(path); err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for %s", path)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (a *app) preflightKVM() error {
	if a.kvmDevice == "" {
		return nil
	}
	info, err := os.Stat(a.kvmDevice)
	if err != nil {
		return fmt.Errorf("KVM device %s is not visible in the node container; enable host KVM and pass /dev/kvm before using firecracker runtime: %w", a.kvmDevice, err)
	}
	if info.Mode()&os.ModeDevice == 0 {
		return fmt.Errorf("KVM path %s exists but is not a device", a.kvmDevice)
	}
	log.Printf("KVM device visible: %s", a.kvmDevice)
	return nil
}

func (a *app) preflightFirecracker() error {
	if err := a.preflightKVM(); err != nil {
		return err
	}
	required := map[string]string{
		"firecracker binary": a.firecrackerBin,
		"firecracker kernel": a.firecrackerKernel,
	}
	for name, path := range required {
		info, err := os.Stat(path)
		if err != nil {
			return fmt.Errorf("%s %s is not visible in the node container; build Firecracker assets and mount firecracker-assets: %w", name, path, err)
		}
		if info.IsDir() {
			return fmt.Errorf("%s %s is a directory, want file", name, path)
		}
	}
	return nil
}

func imageRootFSBootArgs(command string, readOnly bool, tty bool, workingDir string, env []string, user string, network *firecrackerNetwork) string {
	if command == "" {
		command = "cat /etc/orca-image-ref"
	}
	rootMode := "rw"
	if readOnly {
		rootMode = "ro"
	}
	ttyArg := ""
	if tty {
		ttyArg = " orca.tty=1"
	}
	workdirArg := ""
	if workingDir != "" {
		workdirArg = " orca.workdir_b64=" + base64.StdEncoding.EncodeToString([]byte(workingDir))
	}
	envArg := ""
	if len(env) > 0 {
		envArg = " orca.env_b64=" + base64.StdEncoding.EncodeToString([]byte(strings.Join(env, "\n")))
	}
	userArg := ""
	if user != "" {
		userArg = " orca.user_b64=" + base64.StdEncoding.EncodeToString([]byte(user))
	}
	netArg := ""
	if network != nil {
		netArg = fmt.Sprintf(
			" orca.net_ip=%s orca.net_gateway=%s orca.net_dns=%s",
			network.GuestCIDR,
			network.GatewayIP,
			network.DNS,
		)
	}
	return fmt.Sprintf(
		"root=/dev/vda %s console=ttyS0 quiet loglevel=0 reboot=k panic=1 pci=off init=/init orca.command_b64=%s%s%s%s%s%s",
		rootMode,
		base64.StdEncoding.EncodeToString([]byte(command)),
		ttyArg,
		workdirArg,
		envArg,
		userArg,
		netArg,
	)
}

func setupFirecrackerNetwork(sessionID, dns string) (firecrackerNetwork, error) {
	network := firecrackerSessionNetwork(sessionID, dns)
	_ = cleanupFirecrackerNetwork(network)
	script := fmt.Sprintf(`
set -eu
ip tuntap add dev %[1]s mode tap
ip addr add %[2]s dev %[1]s
ip link set dev %[1]s up
sysctl -w net.ipv4.ip_forward=1 >/dev/null
iptables -t nat -C POSTROUTING -s %[3]s -j MASQUERADE 2>/dev/null || iptables -t nat -A POSTROUTING -s %[3]s -j MASQUERADE
iptables -C FORWARD -i %[1]s -j ACCEPT 2>/dev/null || iptables -A FORWARD -i %[1]s -j ACCEPT
iptables -C FORWARD -o %[1]s -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT 2>/dev/null || iptables -A FORWARD -o %[1]s -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT
`, network.TapName, network.HostCIDR, network.GuestCIDR)
	if err := runCommand("sh", "-lc", script); err != nil {
		_ = cleanupFirecrackerNetwork(network)
		return firecrackerNetwork{}, err
	}
	return network, nil
}

func cleanupFirecrackerNetwork(network firecrackerNetwork) error {
	script := fmt.Sprintf(`
iptables -t nat -D POSTROUTING -s %[2]s -j MASQUERADE 2>/dev/null || true
iptables -D FORWARD -i %[1]s -j ACCEPT 2>/dev/null || true
iptables -D FORWARD -o %[1]s -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT 2>/dev/null || true
ip link del %[1]s 2>/dev/null || true
`, network.TapName, network.GuestCIDR)
	return runCommand("sh", "-lc", script)
}

func firecrackerSessionNetwork(sessionID, dns string) firecrackerNetwork {
	if dns == "" {
		dns = "1.1.1.1"
	}
	sum := fnv.New32a()
	_, _ = sum.Write([]byte(sessionID))
	n := sum.Sum32()
	third := 16 + int(n%200)
	base := 4 + int((n/200)%60)*4
	hostIP := fmt.Sprintf("172.30.%d.%d", third, base+1)
	guestIP := fmt.Sprintf("172.30.%d.%d", third, base+2)
	tapSuffix := strings.ReplaceAll(sessionID, "-", "")
	if len(tapSuffix) > 10 {
		tapSuffix = tapSuffix[:10]
	}
	if tapSuffix == "" {
		tapSuffix = fmt.Sprintf("%08x", n)
	}
	return firecrackerNetwork{
		TapName:   "tap" + tapSuffix,
		HostCIDR:  hostIP + "/30",
		GuestCIDR: guestIP + "/30",
		GatewayIP: hostIP,
		GuestIP:   guestIP,
		GuestMAC:  fmt.Sprintf("06:00:%02x:%02x:%02x:%02x", byte(n>>24), byte(n>>16), byte(n>>8), byte(n)),
		DNS:       dns,
	}
}

func writeFirecrackerConfig(path, kernelPath, rootfsSocket string, rootfsReadOnly bool, logPath, bootArgs string, vcpuCount, memoryMiB int, network *firecrackerNetwork) error {
	bootSource := map[string]any{
		"kernel_image_path": kernelPath,
		"boot_args":         bootArgs,
	}
	drives := []map[string]any{
		{
			"drive_id":       "rootfs",
			"is_root_device": true,
			"socket":         rootfsSocket,
		},
	}
	cfg := map[string]any{
		"boot-source": bootSource,
		"drives":      drives,
		"machine-config": map[string]any{
			"vcpu_count":        vcpuCount,
			"mem_size_mib":      memoryMiB,
			"track_dirty_pages": false,
		},
		"logger": map[string]any{
			"log_path":        logPath,
			"level":           "Info",
			"show_level":      true,
			"show_log_origin": true,
		},
	}
	if network != nil {
		cfg["network-interfaces"] = []map[string]any{
			{
				"iface_id":      "eth0",
				"guest_mac":     network.GuestMAC,
				"host_dev_name": network.TapName,
			},
		}
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0o644)
}

func orcaInitLines(s string) string {
	var lines []string
	capturingCommandOutput := false
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		switch {
		case strings.Contains(line, "orca-init: started image-rootfs command="):
			capturingCommandOutput = true
			lines = append(lines, line)
		case strings.Contains(line, "orca-init: command ok") || strings.Contains(line, "orca-init: command failed"):
			capturingCommandOutput = false
			lines = append(lines, line)
		case strings.Contains(line, "orca-init:") || strings.Contains(line, "orca-stdout:") || strings.Contains(line, "orca-stderr:") || strings.Contains(line, "orca-timing:"):
			lines = append(lines, line)
		case capturingCommandOutput:
			lines = append(lines, "orca-stdout: "+line)
		}
	}
	return strings.Join(lines, "\n")
}

func timingsJSON(timings []firecrackerStepTiming) string {
	raw, err := json.Marshal(timings)
	if err != nil {
		return "[]"
	}
	return string(raw)
}

func tail(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[len(s)-max:]
}

func normalizeRuntime(runtime, legacyFrontend string) string {
	if runtime != "" {
		return runtime
	}
	switch legacyFrontend {
	case "":
		return "http-block"
	default:
		return legacyFrontend
	}
}

func queryInt(w http.ResponseWriter, r *http.Request, name string) (int64, bool) {
	v := r.URL.Query().Get(name)
	if v == "" {
		http.Error(w, "missing query parameter "+name, http.StatusBadRequest)
		return 0, false
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		http.Error(w, "invalid query parameter "+name, http.StatusBadRequest)
		return 0, false
	}
	return n, true
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	defer r.Body.Close()
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	if errors.Is(err, storage.ErrNotFound) {
		status = http.StatusNotFound
	} else if strings.Contains(err.Error(), "exceeds") || strings.Contains(err.Error(), "invalid") {
		status = http.StatusBadRequest
	}
	http.Error(w, err.Error(), status)
}

func readLimited(r *http.Request, max int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r.Body, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("request body exceeds %d bytes", max)
	}
	return data, nil
}

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		log.Printf("%s %s %s", r.Method, r.URL.String(), time.Since(start))
	})
}

func getenv(k, fallback string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return fallback
}

func mustenv(k string) string {
	v := os.Getenv(k)
	if v == "" {
		log.Fatalf("missing env %s", k)
	}
	return v
}

func mustInt64(v string) int64 {
	n, err := strconv.ParseInt(v, 10, 64)
	must(err)
	return n
}

func must(err error) {
	if err != nil {
		log.Fatal(err)
	}
}
