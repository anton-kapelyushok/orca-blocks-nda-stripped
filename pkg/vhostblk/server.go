package vhostblk

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/bits"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

const (
	vhostUserVersion       = 0x1
	vhostUserReplyFlag     = 0x4
	vhostUserNeedReplyFlag = 0x8

	vhostUserGetFeatures         = 1
	vhostUserSetFeatures         = 2
	vhostUserSetOwner            = 3
	vhostUserResetOwner          = 4
	vhostUserSetMemTable         = 5
	vhostUserSetVringNum         = 8
	vhostUserSetVringAddr        = 9
	vhostUserSetVringBase        = 10
	vhostUserGetVringBase        = 11
	vhostUserSetVringKick        = 12
	vhostUserSetVringCall        = 13
	vhostUserSetVringErr         = 14
	vhostUserGetProtocolFeatures = 15
	vhostUserSetProtocolFeatures = 16
	vhostUserGetQueueNum         = 17
	vhostUserSetVringEnable      = 18
	vhostUserGetConfig           = 24
	vhostUserSetConfig           = 25
	vhostUserResetDevice         = 34

	virtioBlkFSizeMax     = 1
	virtioBlkFSegMax      = 2
	virtioBlkFFlush       = 9
	virtioBlkFBlkSize     = 6
	virtioFVersion1       = 32
	vhostUserFProto       = 30
	protocolFReplyAck     = 3
	protocolFConfig       = 9
	protocolFReset        = 13
	vringDescFNext        = 1
	vringDescFWrite       = 2
	virtioBlkTIn          = 0
	virtioBlkTOut         = 1
	virtioBlkTFlush       = 4
	virtioBlkSOK          = 0
	virtioBlkSIOErr       = 1
	virtioBlkSUnsupported = 2
)

type Options struct {
	StatsPath string
	ReadOnly  bool
	Verbose   bool
	Logger    *log.Logger
	OnStats   func(Stats)
}

type Device interface {
	Size() uint64
	ReadAt(ctx context.Context, dst []byte, offset uint64) (int, error)
	WriteAt(ctx context.Context, src []byte, offset uint64) (int, error)
	Flush(ctx context.Context) error
}

type Stats struct {
	StartedAt             string            `json:"started_at"`
	Requests              uint64            `json:"requests"`
	ReadRequests          uint64            `json:"read_requests"`
	WriteRequests         uint64            `json:"write_requests"`
	FlushRequests         uint64            `json:"flush_requests"`
	UnsupportedRequests   uint64            `json:"unsupported_requests"`
	BytesRead             uint64            `json:"bytes_read"`
	BytesWritten          uint64            `json:"bytes_written"`
	FileReadOps           uint64            `json:"file_read_ops"`
	FileWriteOps          uint64            `json:"file_write_ops"`
	CacheReadHits         uint64            `json:"cache_read_hits"`
	CacheReadMisses       uint64            `json:"cache_read_misses"`
	CacheHitBytes         uint64            `json:"cache_hit_bytes"`
	CacheMissBytes        uint64            `json:"cache_miss_bytes"`
	CachedBlocks          uint64            `json:"cached_blocks"`
	UniqueReadBlocks4K    uint64            `json:"unique_read_blocks_4k"`
	UniqueWriteBlocks4K   uint64            `json:"unique_write_blocks_4k"`
	ReadSizeHistogram     map[string]uint64 `json:"read_size_histogram"`
	WriteSizeHistogram    map[string]uint64 `json:"write_size_histogram"`
	ReadLatencyHistogram  map[string]uint64 `json:"read_latency_histogram"`
	WriteLatencyHistogram map[string]uint64 `json:"write_latency_histogram"`
	SlowRequests          []SlowRequest     `json:"slow_requests,omitempty"`
	ControlMessages       map[string]uint64 `json:"control_messages"`
	mu                    sync.Mutex
	readBlocks            map[uint64]struct{}
	writeBlocks           map[uint64]struct{}
}

type SlowRequest struct {
	At         string `json:"at"`
	Op         string `json:"op"`
	Offset     uint64 `json:"offset"`
	Length     int    `json:"length"`
	DurationMS int64  `json:"duration_ms"`
	Error      string `json:"error,omitempty"`
}

func newStats() *Stats {
	return &Stats{
		StartedAt:             time.Now().UTC().Format(time.RFC3339Nano),
		ReadSizeHistogram:     map[string]uint64{},
		WriteSizeHistogram:    map[string]uint64{},
		ReadLatencyHistogram:  map[string]uint64{},
		WriteLatencyHistogram: map[string]uint64{},
		ControlMessages:       map[string]uint64{},
		readBlocks:            map[uint64]struct{}{},
		writeBlocks:           map[uint64]struct{}{},
	}
}

func (s *Stats) recordControl(request uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ControlMessages[requestName(request)]++
}

func (s *Stats) recordRead(offset uint64, length int) {
	atomic.AddUint64(&s.Requests, 1)
	atomic.AddUint64(&s.ReadRequests, 1)
	atomic.AddUint64(&s.BytesRead, uint64(length))
	s.mu.Lock()
	s.ReadSizeHistogram[sizeBucket(uint64(length))]++
	for block := offset / 4096; block <= (offset+uint64(length)-1)/4096 && length > 0; block++ {
		s.readBlocks[block] = struct{}{}
	}
	s.UniqueReadBlocks4K = uint64(len(s.readBlocks))
	s.mu.Unlock()
}

func (s *Stats) recordFileRead() {
	atomic.AddUint64(&s.FileReadOps, 1)
}

func (s *Stats) recordCacheHit(length int) {
	atomic.AddUint64(&s.CacheReadHits, 1)
	atomic.AddUint64(&s.CacheHitBytes, uint64(length))
}

func (s *Stats) recordCacheMiss(length int) {
	atomic.AddUint64(&s.CacheReadMisses, 1)
	atomic.AddUint64(&s.CacheMissBytes, uint64(length))
}

func (s *Stats) recordWrite(offset uint64, length int) {
	atomic.AddUint64(&s.Requests, 1)
	atomic.AddUint64(&s.WriteRequests, 1)
	atomic.AddUint64(&s.BytesWritten, uint64(length))
	atomic.AddUint64(&s.FileWriteOps, 1)
	s.mu.Lock()
	s.WriteSizeHistogram[sizeBucket(uint64(length))]++
	for block := offset / 4096; block <= (offset+uint64(length)-1)/4096 && length > 0; block++ {
		s.writeBlocks[block] = struct{}{}
	}
	s.UniqueWriteBlocks4K = uint64(len(s.writeBlocks))
	s.mu.Unlock()
}

func (s *Stats) recordFlush() {
	atomic.AddUint64(&s.Requests, 1)
	atomic.AddUint64(&s.FlushRequests, 1)
}

func (s *Stats) recordUnsupported() {
	atomic.AddUint64(&s.Requests, 1)
	atomic.AddUint64(&s.UnsupportedRequests, 1)
}

func (s *Stats) recordReadLatency(offset uint64, length int, duration time.Duration, err error) {
	s.recordRequestLatency("read", offset, length, duration, err)
}

func (s *Stats) recordWriteLatency(offset uint64, length int, duration time.Duration, err error) {
	s.recordRequestLatency("write", offset, length, duration, err)
}

func (s *Stats) recordRequestLatency(op string, offset uint64, length int, duration time.Duration, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	bucket := latencyBucket(duration)
	if op == "read" {
		s.ReadLatencyHistogram[bucket]++
	} else {
		s.WriteLatencyHistogram[bucket]++
	}
	if duration >= 100*time.Millisecond || err != nil {
		s.SlowRequests = append(s.SlowRequests, SlowRequest{
			At:         time.Now().UTC().Format(time.RFC3339Nano),
			Op:         op,
			Offset:     offset,
			Length:     length,
			DurationMS: duration.Milliseconds(),
			Error:      errorString(err),
		})
		if len(s.SlowRequests) > 64 {
			s.SlowRequests = append([]SlowRequest(nil), s.SlowRequests[len(s.SlowRequests)-64:]...)
		}
	}
}

func (s *Stats) snapshot() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := *s
	out.Requests = atomic.LoadUint64(&s.Requests)
	out.ReadRequests = atomic.LoadUint64(&s.ReadRequests)
	out.WriteRequests = atomic.LoadUint64(&s.WriteRequests)
	out.FlushRequests = atomic.LoadUint64(&s.FlushRequests)
	out.UnsupportedRequests = atomic.LoadUint64(&s.UnsupportedRequests)
	out.BytesRead = atomic.LoadUint64(&s.BytesRead)
	out.BytesWritten = atomic.LoadUint64(&s.BytesWritten)
	out.FileReadOps = atomic.LoadUint64(&s.FileReadOps)
	out.FileWriteOps = atomic.LoadUint64(&s.FileWriteOps)
	out.CacheReadHits = atomic.LoadUint64(&s.CacheReadHits)
	out.CacheReadMisses = atomic.LoadUint64(&s.CacheReadMisses)
	out.CacheHitBytes = atomic.LoadUint64(&s.CacheHitBytes)
	out.CacheMissBytes = atomic.LoadUint64(&s.CacheMissBytes)
	out.UniqueReadBlocks4K = uint64(len(s.readBlocks))
	out.UniqueWriteBlocks4K = uint64(len(s.writeBlocks))
	out.ReadSizeHistogram = cloneMap(s.ReadSizeHistogram)
	out.WriteSizeHistogram = cloneMap(s.WriteSizeHistogram)
	out.ReadLatencyHistogram = cloneMap(s.ReadLatencyHistogram)
	out.WriteLatencyHistogram = cloneMap(s.WriteLatencyHistogram)
	out.ControlMessages = cloneMap(s.ControlMessages)
	out.SlowRequests = append([]SlowRequest(nil), s.SlowRequests...)
	out.readBlocks = nil
	out.writeBlocks = nil
	return out
}

type memoryRegion struct {
	guestPhys uint64
	size      uint64
	userAddr  uint64
	mmapBase  []byte
	data      []byte
}

type queue struct {
	index      uint32
	num        uint32
	descAddr   uint64
	availAddr  uint64
	usedAddr   uint64
	lastAvail  uint16
	kickFD     int
	callFD     int
	enabled    bool
	processing int32
}

type server struct {
	ctx           context.Context
	opts          Options
	device        Device
	size          uint64
	stats         *Stats
	regions       []memoryRegion
	queues        map[uint32]*queue
	features      uint64
	protoFeatures uint64
	negotiated    uint64
	mu            sync.Mutex
	memMu         sync.RWMutex
	logger        *log.Logger
}

type message struct {
	request uint32
	flags   uint32
	payload []byte
	fds     []int
}

func Serve(ctx context.Context, socketPath string, device Device, opts Options) error {
	if socketPath == "" {
		return fmt.Errorf("socket path is required")
	}
	if device == nil {
		return fmt.Errorf("device is required")
	}
	logger := opts.Logger
	if logger == nil {
		logger = log.Default()
	}
	s := &server{
		ctx:    ctx,
		opts:   opts,
		device: device,
		size:   device.Size(),
		stats:  newStats(),
		queues: map[uint32]*queue{},
		logger: logger,
	}
	s.features = bit(virtioFVersion1) | bit(vhostUserFProto) | bit(virtioBlkFFlush) | bit(virtioBlkFBlkSize) | bit(virtioBlkFSizeMax) | bit(virtioBlkFSegMax)
	s.protoFeatures = bit(protocolFReplyAck) | bit(protocolFConfig) | bit(protocolFReset)

	if err := os.RemoveAll(socketPath); err != nil {
		return err
	}
	addr := net.UnixAddr{Name: socketPath, Net: "unix"}
	ln, err := net.ListenUnix("unix", &addr)
	if err != nil {
		return err
	}
	defer ln.Close()
	defer os.Remove(socketPath)

	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()

	logger.Printf("serving vhost-user-blk socket=%s size=%d readonly=%v", socketPath, s.size, opts.ReadOnly)
	for {
		conn, err := ln.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			return err
		}
		if err := s.serveConn(ctx, conn); err != nil && ctx.Err() == nil {
			logger.Printf("serve failed: %v", err)
		}
		s.resetConnectionState()
	}
	s.publishStats()
	if opts.StatsPath != "" {
		if err := s.writeStats(opts.StatsPath); err != nil {
			logger.Printf("write stats failed: %v", err)
		}
	}
	s.close()
	return nil
}

func (s *server) serveConn(ctx context.Context, conn *net.UnixConn) error {
	defer conn.Close()
	for {
		select {
		case <-ctx.Done():
			return nil
		default:
		}
		msg, err := recvMessage(conn)
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, unix.ECONNRESET) {
				return nil
			}
			return err
		}
		if s.opts.Verbose {
			s.logger.Printf("control request=%s size=%d fds=%d flags=0x%x", requestName(msg.request), len(msg.payload), len(msg.fds), msg.flags)
		}
		s.stats.recordControl(msg.request)
		if err := s.handleMessage(conn, msg); err != nil {
			return fmt.Errorf("%s: %w", requestName(msg.request), err)
		}
	}
}

func recvMessage(conn *net.UnixConn) (message, error) {
	buf := make([]byte, 12)
	oob := make([]byte, unix.CmsgSpace(64*4))
	n, oobn, _, _, err := conn.ReadMsgUnix(buf, oob)
	if err != nil {
		return message{}, err
	}
	if n == 0 {
		return message{}, io.EOF
	}
	if n < 12 {
		return message{}, fmt.Errorf("short vhost-user header: %d", n)
	}
	size := int(binary.LittleEndian.Uint32(buf[8:12]))
	fds := []int{}
	if oobn > 0 {
		msgs, err := unix.ParseSocketControlMessage(oob[:oobn])
		if err != nil {
			return message{}, err
		}
		for _, cmsg := range msgs {
			rights, err := unix.ParseUnixRights(&cmsg)
			if err != nil {
				return message{}, err
			}
			fds = append(fds, rights...)
		}
	}
	payload := make([]byte, size)
	if size > 0 {
		if _, err := io.ReadFull(conn, payload); err != nil {
			closeFds(fds)
			return message{}, err
		}
	}
	return message{
		request: binary.LittleEndian.Uint32(buf[0:4]),
		flags:   binary.LittleEndian.Uint32(buf[4:8]),
		payload: payload,
		fds:     fds,
	}, nil
}

func sendReply(conn *net.UnixConn, request uint32, payload []byte) error {
	header := make([]byte, 12+len(payload))
	binary.LittleEndian.PutUint32(header[0:4], request)
	binary.LittleEndian.PutUint32(header[4:8], vhostUserVersion|vhostUserReplyFlag)
	binary.LittleEndian.PutUint32(header[8:12], uint32(len(payload)))
	copy(header[12:], payload)
	_, err := conn.Write(header)
	return err
}

func sendU64Reply(conn *net.UnixConn, request uint32, value uint64) error {
	payload := make([]byte, 8)
	binary.LittleEndian.PutUint64(payload, value)
	return sendReply(conn, request, payload)
}

func sendAckIfNeeded(conn *net.UnixConn, msg message) error {
	if msg.flags&vhostUserNeedReplyFlag == 0 {
		return nil
	}
	return sendU64Reply(conn, msg.request, 0)
}

func (s *server) handleMessage(conn *net.UnixConn, msg message) error {
	switch msg.request {
	case vhostUserGetFeatures:
		return sendU64Reply(conn, msg.request, s.features)
	case vhostUserSetFeatures:
		s.negotiated = le64(msg.payload)
		return sendAckIfNeeded(conn, msg)
	case vhostUserGetProtocolFeatures:
		return sendU64Reply(conn, msg.request, s.protoFeatures)
	case vhostUserSetProtocolFeatures:
		s.protoFeatures = le64(msg.payload)
		return sendAckIfNeeded(conn, msg)
	case vhostUserGetQueueNum:
		return sendU64Reply(conn, msg.request, 1)
	case vhostUserSetOwner, vhostUserResetOwner:
		return sendAckIfNeeded(conn, msg)
	case vhostUserSetMemTable:
		if err := s.setMemTable(msg.payload, msg.fds); err != nil {
			return err
		}
		return sendAckIfNeeded(conn, msg)
	case vhostUserSetVringNum:
		q, err := s.queueFromPayload(msg.payload)
		if err != nil {
			return err
		}
		q.num = binary.LittleEndian.Uint32(msg.payload[4:8])
		return sendAckIfNeeded(conn, msg)
	case vhostUserSetVringAddr:
		if len(msg.payload) < 40 {
			return fmt.Errorf("short vring addr payload: %d", len(msg.payload))
		}
		q, err := s.queueFromPayload(msg.payload)
		if err != nil {
			return err
		}
		q.descAddr = binary.LittleEndian.Uint64(msg.payload[8:16])
		q.usedAddr = binary.LittleEndian.Uint64(msg.payload[16:24])
		q.availAddr = binary.LittleEndian.Uint64(msg.payload[24:32])
		return sendAckIfNeeded(conn, msg)
	case vhostUserSetVringBase:
		q, err := s.queueFromPayload(msg.payload)
		if err != nil {
			return err
		}
		q.lastAvail = uint16(binary.LittleEndian.Uint32(msg.payload[4:8]))
		return sendAckIfNeeded(conn, msg)
	case vhostUserGetVringBase:
		if len(msg.payload) < 8 {
			return fmt.Errorf("short get vring base payload: %d", len(msg.payload))
		}
		q, err := s.queueFromPayload(msg.payload)
		if err != nil {
			return err
		}
		payload := make([]byte, 8)
		binary.LittleEndian.PutUint32(payload[0:4], q.index)
		binary.LittleEndian.PutUint32(payload[4:8], uint32(q.lastAvail))
		return sendReply(conn, msg.request, payload)
	case vhostUserSetVringKick:
		return s.setVringFD(msg, true)
	case vhostUserSetVringCall:
		return s.setVringFD(msg, false)
	case vhostUserSetVringErr:
		closeFds(msg.fds)
		return sendAckIfNeeded(conn, msg)
	case vhostUserSetVringEnable:
		q, err := s.queueFromPayload(msg.payload)
		if err != nil {
			return err
		}
		q.enabled = binary.LittleEndian.Uint32(msg.payload[4:8]) != 0
		if q.enabled {
			go s.processQueue(q)
		}
		return sendAckIfNeeded(conn, msg)
	case vhostUserGetConfig:
		return s.getConfig(conn, msg)
	case vhostUserSetConfig:
		return sendAckIfNeeded(conn, msg)
	case vhostUserResetDevice:
		return sendAckIfNeeded(conn, msg)
	default:
		closeFds(msg.fds)
		return fmt.Errorf("unsupported request id=%d size=%d", msg.request, len(msg.payload))
	}
}

func (s *server) queueFromPayload(payload []byte) (*queue, error) {
	if len(payload) < 8 {
		return nil, fmt.Errorf("short vring payload: %d", len(payload))
	}
	index := binary.LittleEndian.Uint32(payload[0:4])
	if index != 0 {
		return nil, fmt.Errorf("only queue 0 is supported, got %d", index)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	q := s.queues[index]
	if q == nil {
		q = &queue{index: index, kickFD: -1, callFD: -1}
		s.queues[index] = q
	}
	return q, nil
}

func (s *server) setVringFD(msg message, kick bool) error {
	q, err := s.queueFromPayload(msg.payload)
	if err != nil {
		closeFds(msg.fds)
		return err
	}
	fd := -1
	if len(msg.fds) > 0 {
		fd = msg.fds[0]
		for _, extra := range msg.fds[1:] {
			_ = unix.Close(extra)
		}
	}
	if kick {
		if q.kickFD >= 0 {
			_ = unix.Close(q.kickFD)
		}
		q.kickFD = fd
		go s.watchKick(q)
	} else {
		if q.callFD >= 0 {
			_ = unix.Close(q.callFD)
		}
		q.callFD = fd
	}
	return nil
}

func (s *server) setMemTable(payload []byte, fds []int) error {
	if len(payload) < 8 {
		closeFds(fds)
		return fmt.Errorf("short mem table payload: %d", len(payload))
	}
	nregions := int(binary.LittleEndian.Uint32(payload[0:4]))
	if len(fds) < nregions {
		closeFds(fds)
		return fmt.Errorf("mem table has %d regions but only %d fds", nregions, len(fds))
	}
	if len(payload) < 8+nregions*32 {
		closeFds(fds)
		return fmt.Errorf("short mem table regions: %d", len(payload))
	}
	s.memMu.Lock()
	defer s.memMu.Unlock()
	s.unmapRegions()
	regions := make([]memoryRegion, 0, nregions)
	pageSize := uint64(os.Getpagesize())
	for i := 0; i < nregions; i++ {
		base := 8 + i*32
		guestPhys := binary.LittleEndian.Uint64(payload[base : base+8])
		size := binary.LittleEndian.Uint64(payload[base+8 : base+16])
		userAddr := binary.LittleEndian.Uint64(payload[base+16 : base+24])
		mmapOffset := binary.LittleEndian.Uint64(payload[base+24 : base+32])
		alignedOffset := mmapOffset & ^(pageSize - 1)
		delta := mmapOffset - alignedOffset
		mapLen := int(size + delta)
		mapped, err := unix.Mmap(fds[i], int64(alignedOffset), mapLen, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
		if err != nil {
			closeFds(fds)
			return fmt.Errorf("mmap region %d: %w", i, err)
		}
		regions = append(regions, memoryRegion{
			guestPhys: guestPhys,
			size:      size,
			userAddr:  userAddr,
			mmapBase:  mapped,
			data:      mapped[delta : delta+size],
		})
	}
	closeFds(fds)
	s.regions = regions
	return nil
}

func (s *server) getConfig(conn *net.UnixConn, msg message) error {
	if len(msg.payload) < 8 {
		return fmt.Errorf("short get config payload: %d", len(msg.payload))
	}
	offset := binary.LittleEndian.Uint32(msg.payload[0:4])
	config := s.blockConfig()
	if int(offset) > len(config) {
		return fmt.Errorf("config offset out of range: %d", offset)
	}
	payload := make([]byte, len(msg.payload))
	copy(payload, msg.payload)
	dataLen := len(payload) - 12
	if dataLen > len(config)-int(offset) {
		dataLen = len(config) - int(offset)
	}
	copy(payload[12:12+dataLen], config[int(offset):int(offset)+dataLen])
	return sendReply(conn, msg.request, payload)
}

func (s *server) blockConfig() []byte {
	cfg := make([]byte, 128)
	binary.LittleEndian.PutUint64(cfg[0:8], s.size/512) // capacity sectors
	binary.LittleEndian.PutUint32(cfg[8:12], 1<<20)     // size_max
	binary.LittleEndian.PutUint32(cfg[12:16], 128)      // seg_max
	binary.LittleEndian.PutUint32(cfg[20:24], 512)      // blk_size
	cfg[24] = 0                                         // physical_block_exp
	cfg[25] = 0                                         // alignment_offset
	binary.LittleEndian.PutUint16(cfg[26:28], 1)        // min_io_size
	binary.LittleEndian.PutUint32(cfg[28:32], 1)        // opt_io_size
	cfg[32] = 1                                         // writeback
	return cfg
}

func (s *server) watchKick(q *queue) {
	if q.kickFD < 0 {
		return
	}
	var buf [8]byte
	for {
		_, err := unix.Read(q.kickFD, buf[:])
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) {
				_, pollErr := unix.Poll([]unix.PollFd{{Fd: int32(q.kickFD), Events: unix.POLLIN}}, -1)
				if pollErr == nil || errors.Is(pollErr, unix.EINTR) {
					continue
				}
			}
			if s.opts.Verbose {
				s.logger.Printf("kick watcher exiting: %v", err)
			}
			return
		}
		if s.opts.Verbose {
			s.logger.Printf("queue %d kicked", q.index)
		}
		s.processQueue(q)
	}
}

func (s *server) processQueue(q *queue) {
	if !q.enabled || q.num == 0 || q.descAddr == 0 || q.availAddr == 0 || q.usedAddr == 0 {
		return
	}
	if !atomic.CompareAndSwapInt32(&q.processing, 0, 1) {
		return
	}
	defer atomic.StoreInt32(&q.processing, 0)
	for {
		processed := func() bool {
			s.memMu.RLock()
			defer s.memMu.RUnlock()

			availHdr, ok := s.sliceUser(q.availAddr, 4)
			if !ok {
				s.logger.Printf("avail ring not mapped addr=0x%x", q.availAddr)
				return false
			}
			availIdx := binary.LittleEndian.Uint16(availHdr[2:4])
			if q.lastAvail == availIdx {
				return false
			}
			ringOffset := q.availAddr + 4 + uint64(q.lastAvail%uint16(q.num))*2
			headRaw, ok := s.sliceUser(ringOffset, 2)
			if !ok {
				s.logger.Printf("avail head not mapped addr=0x%x", ringOffset)
				return false
			}
			head := binary.LittleEndian.Uint16(headRaw)
			usedLen := s.handleDescriptorChain(q, head)
			if err := s.pushUsed(q, head, usedLen); err != nil {
				s.logger.Printf("push used failed: %v", err)
				return false
			}
			q.lastAvail++
			s.signalUsed(q)
			return true
		}()
		if !processed {
			return
		}
	}
}

type descriptor struct {
	addr  uint64
	len   uint32
	flags uint16
	next  uint16
}

func (s *server) readDescriptor(q *queue, index uint16) (descriptor, bool) {
	if uint32(index) >= q.num {
		return descriptor{}, false
	}
	raw, ok := s.sliceUser(q.descAddr+uint64(index)*16, 16)
	if !ok {
		return descriptor{}, false
	}
	return descriptor{
		addr:  binary.LittleEndian.Uint64(raw[0:8]),
		len:   binary.LittleEndian.Uint32(raw[8:12]),
		flags: binary.LittleEndian.Uint16(raw[12:14]),
		next:  binary.LittleEndian.Uint16(raw[14:16]),
	}, true
}

func (s *server) descriptorChain(q *queue, head uint16) ([]descriptor, bool) {
	chain := []descriptor{}
	seen := map[uint16]bool{}
	cur := head
	for {
		if seen[cur] || len(chain) > int(q.num) {
			return nil, false
		}
		seen[cur] = true
		desc, ok := s.readDescriptor(q, cur)
		if !ok {
			return nil, false
		}
		chain = append(chain, desc)
		if desc.flags&vringDescFNext == 0 {
			return chain, true
		}
		cur = desc.next
	}
}

func (s *server) handleDescriptorChain(q *queue, head uint16) uint32 {
	chain, ok := s.descriptorChain(q, head)
	if !ok || len(chain) < 2 {
		return 0
	}
	header, ok := s.sliceGuest(chain[0].addr, int(chain[0].len))
	if !ok || len(header) < 16 {
		return s.completeWithStatus(chain, virtioBlkSIOErr, 0)
	}
	reqType := binary.LittleEndian.Uint32(header[0:4])
	sector := binary.LittleEndian.Uint64(header[8:16])
	offset := sector * 512
	dataDescs := chain[1 : len(chain)-1]
	statusDesc := chain[len(chain)-1]
	status := byte(virtioBlkSOK)
	var used uint32 = 1
	switch reqType {
	case virtioBlkTIn:
		if s.opts.Verbose {
			s.logger.Printf("blk read sector=%d offset=%d descs=%d", sector, offset, len(dataDescs))
		}
		var transferred int
		for _, desc := range dataDescs {
			dst, ok := s.sliceGuest(desc.addr, int(desc.len))
			if !ok || desc.flags&vringDescFWrite == 0 {
				status = virtioBlkSIOErr
				break
			}
			n, err := s.readAt(dst, offset+uint64(transferred))
			if err != nil && !errors.Is(err, io.EOF) {
				status = virtioBlkSIOErr
				break
			}
			if n < len(dst) {
				clear(dst[n:])
			}
			transferred += len(dst)
		}
		used += uint32(transferred)
	case virtioBlkTOut:
		if s.opts.Verbose {
			s.logger.Printf("blk write sector=%d offset=%d descs=%d", sector, offset, len(dataDescs))
		}
		if s.opts.ReadOnly {
			status = virtioBlkSIOErr
			break
		}
		var transferred int
		for _, desc := range dataDescs {
			src, ok := s.sliceGuest(desc.addr, int(desc.len))
			if !ok || desc.flags&vringDescFWrite != 0 {
				status = virtioBlkSIOErr
				break
			}
			started := time.Now()
			n, err := s.device.WriteAt(s.ctx, src, offset+uint64(transferred))
			s.stats.recordWriteLatency(offset+uint64(transferred), len(src), time.Since(started), err)
			if err != nil {
				status = virtioBlkSIOErr
				break
			}
			s.invalidateCache(offset+uint64(transferred), n)
			s.stats.recordWrite(offset+uint64(transferred), n)
			s.publishStats()
			transferred += len(src)
		}
	case virtioBlkTFlush:
		if s.opts.Verbose {
			s.logger.Printf("blk flush")
		}
		s.stats.recordFlush()
		if !s.opts.ReadOnly {
			if err := s.device.Flush(s.ctx); err != nil {
				status = virtioBlkSIOErr
			}
		}
		s.publishStats()
	default:
		s.stats.recordUnsupported()
		s.publishStats()
		status = virtioBlkSUnsupported
	}
	return s.completeWithStatus([]descriptor{statusDesc}, status, used)
}

func (s *server) completeWithStatus(chain []descriptor, status byte, used uint32) uint32 {
	if len(chain) == 0 {
		return used
	}
	statusDesc := chain[len(chain)-1]
	dst, ok := s.sliceGuest(statusDesc.addr, int(statusDesc.len))
	if ok && len(dst) > 0 && statusDesc.flags&vringDescFWrite != 0 {
		dst[0] = status
	}
	return used
}

func (s *server) readAt(dst []byte, offset uint64) (int, error) {
	s.stats.recordRead(offset, len(dst))
	started := time.Now()
	n, err := s.device.ReadAt(s.ctx, dst, offset)
	s.stats.recordReadLatency(offset, len(dst), time.Since(started), err)
	s.stats.recordFileRead()
	s.publishStats()
	return n, err
}

func (s *server) invalidateCache(offset uint64, length int) {
}

func (s *server) cachedBlocks() uint64 {
	return 0
}

func (s *server) publishStats() {
	if s.opts.OnStats == nil {
		return
	}
	snapshot := s.stats.snapshot()
	snapshot.CachedBlocks = s.cachedBlocks()
	s.opts.OnStats(snapshot)
}

func (s *server) pushUsed(q *queue, head uint16, usedLen uint32) error {
	usedHdr, ok := s.sliceUser(q.usedAddr, 4)
	if !ok {
		return fmt.Errorf("used ring header not mapped")
	}
	usedIdx := binary.LittleEndian.Uint16(usedHdr[2:4])
	elemAddr := q.usedAddr + 4 + uint64(usedIdx%uint16(q.num))*8
	elem, ok := s.sliceUser(elemAddr, 8)
	if !ok {
		return fmt.Errorf("used ring element not mapped")
	}
	binary.LittleEndian.PutUint32(elem[0:4], uint32(head))
	binary.LittleEndian.PutUint32(elem[4:8], usedLen)
	binary.LittleEndian.PutUint16(usedHdr[2:4], usedIdx+1)
	return nil
}

func (s *server) signalUsed(q *queue) {
	if q.callFD < 0 {
		return
	}
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], 1)
	_, _ = unix.Write(q.callFD, buf[:])
}

func (s *server) sliceUser(addr uint64, length int) ([]byte, bool) {
	if length < 0 {
		return nil, false
	}
	for _, region := range s.regions {
		if containsRange(region.userAddr, region.size, addr, uint64(length)) {
			off := addr - region.userAddr
			return region.data[off : off+uint64(length)], true
		}
	}
	return nil, false
}

func (s *server) sliceGuest(addr uint64, length int) ([]byte, bool) {
	if length < 0 {
		return nil, false
	}
	for _, region := range s.regions {
		if containsRange(region.guestPhys, region.size, addr, uint64(length)) {
			off := addr - region.guestPhys
			return region.data[off : off+uint64(length)], true
		}
	}
	return nil, false
}

func (s *server) writeStats(path string) error {
	snapshot := s.stats.snapshot()
	snapshot.CachedBlocks = s.cachedBlocks()
	raw, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0o644)
}

func (s *server) close() {
	s.resetConnectionState()
}

func (s *server) resetConnectionState() {
	s.mu.Lock()
	queues := s.queues
	s.queues = map[uint32]*queue{}
	s.mu.Unlock()
	for _, q := range queues {
		if q.kickFD >= 0 {
			_ = unix.Close(q.kickFD)
		}
		if q.callFD >= 0 {
			_ = unix.Close(q.callFD)
		}
	}
	s.memMu.Lock()
	defer s.memMu.Unlock()
	s.unmapRegions()
}

func (s *server) unmapRegions() {
	for _, region := range s.regions {
		_ = unix.Munmap(region.mmapBase)
	}
	s.regions = nil
}

func containsRange(base, size, addr, length uint64) bool {
	if addr < base {
		return false
	}
	offset := addr - base
	return offset <= size && length <= size-offset
}

func le64(payload []byte) uint64 {
	if len(payload) < 8 {
		return 0
	}
	return binary.LittleEndian.Uint64(payload[0:8])
}

func bit(n int) uint64 {
	return uint64(1) << n
}

func closeFds(fds []int) {
	for _, fd := range fds {
		_ = unix.Close(fd)
	}
}

func cloneMap(in map[string]uint64) map[string]uint64 {
	out := map[string]uint64{}
	for k, v := range in {
		out[k] = v
	}
	return out
}

func latencyBucket(d time.Duration) string {
	switch {
	case d < time.Millisecond:
		return "<1ms"
	case d < 5*time.Millisecond:
		return "1-4ms"
	case d < 10*time.Millisecond:
		return "5-9ms"
	case d < 25*time.Millisecond:
		return "10-24ms"
	case d < 50*time.Millisecond:
		return "25-49ms"
	case d < 100*time.Millisecond:
		return "50-99ms"
	case d < 250*time.Millisecond:
		return "100-249ms"
	case d < time.Second:
		return "250-999ms"
	default:
		return ">=1s"
	}
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func requestName(request uint32) string {
	switch request {
	case vhostUserGetFeatures:
		return "GET_FEATURES"
	case vhostUserSetFeatures:
		return "SET_FEATURES"
	case vhostUserSetOwner:
		return "SET_OWNER"
	case vhostUserResetOwner:
		return "RESET_OWNER"
	case vhostUserSetMemTable:
		return "SET_MEM_TABLE"
	case vhostUserSetVringNum:
		return "SET_VRING_NUM"
	case vhostUserSetVringAddr:
		return "SET_VRING_ADDR"
	case vhostUserSetVringBase:
		return "SET_VRING_BASE"
	case vhostUserGetVringBase:
		return "GET_VRING_BASE"
	case vhostUserSetVringKick:
		return "SET_VRING_KICK"
	case vhostUserSetVringCall:
		return "SET_VRING_CALL"
	case vhostUserSetVringErr:
		return "SET_VRING_ERR"
	case vhostUserGetProtocolFeatures:
		return "GET_PROTOCOL_FEATURES"
	case vhostUserSetProtocolFeatures:
		return "SET_PROTOCOL_FEATURES"
	case vhostUserGetQueueNum:
		return "GET_QUEUE_NUM"
	case vhostUserSetVringEnable:
		return "SET_VRING_ENABLE"
	case vhostUserGetConfig:
		return "GET_CONFIG"
	case vhostUserSetConfig:
		return "SET_CONFIG"
	case vhostUserResetDevice:
		return "RESET_DEVICE"
	default:
		return fmt.Sprintf("UNKNOWN_%d", request)
	}
}

func sizeBucket(length uint64) string {
	const kib = 1024
	const mib = 1024 * kib
	switch {
	case length < 4*kib:
		return "<4KiB"
	case length == 4*kib:
		return "4KiB"
	case length <= 8*kib:
		return "5-8KiB"
	case length <= 16*kib:
		return "9-16KiB"
	case length <= 32*kib:
		return "17-32KiB"
	case length <= 64*kib:
		return "33-64KiB"
	case length <= 128*kib:
		return "65-128KiB"
	case length <= 256*kib:
		return "129-256KiB"
	case length <= 512*kib:
		return "257-512KiB"
	case length <= mib:
		return "513KiB-1MiB"
	case length <= 2*mib:
		return "1-2MiB"
	case length <= 4*mib:
		return "2-4MiB"
	default:
		return ">4MiB"
	}
}

var _ = bits.OnesCount64
