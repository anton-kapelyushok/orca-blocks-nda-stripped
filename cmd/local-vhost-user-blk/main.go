package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/anton-kapelyushok/orca-blocks-clean/pkg/vhostblk"
)

type fileDevice struct {
	file *os.File
	size uint64
}

func newFileDevice(file *os.File) (*fileDevice, error) {
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	return &fileDevice{file: file, size: uint64(info.Size())}, nil
}

func (d *fileDevice) Size() uint64 {
	return d.size
}

func (d *fileDevice) ReadAt(_ context.Context, dst []byte, offset uint64) (int, error) {
	return d.file.ReadAt(dst, int64(offset))
}

func (d *fileDevice) WriteAt(_ context.Context, src []byte, offset uint64) (int, error) {
	return d.file.WriteAt(src, int64(offset))
}

func (d *fileDevice) Flush(_ context.Context) error {
	return d.file.Sync()
}

func main() {
	var socketPath string
	var filePath string
	var opts vhostblk.Options
	flag.StringVar(&socketPath, "socket", "", "Unix socket path to listen on")
	flag.StringVar(&filePath, "file", "", "raw file to expose as vhost-user-blk")
	flag.StringVar(&opts.StatsPath, "stats", "", "write JSON stats on shutdown")
	flag.BoolVar(&opts.ReadOnly, "readonly", false, "reject guest writes")
	flag.BoolVar(&opts.Verbose, "verbose", false, "log control-plane and request details")
	flag.Parse()
	if socketPath == "" {
		log.Fatal("-socket is required")
	}
	if filePath == "" {
		log.Fatal("-file is required")
	}
	openMode := os.O_RDWR
	if opts.ReadOnly {
		openMode = os.O_RDONLY
	}
	file, err := os.OpenFile(filePath, openMode, 0)
	if err != nil {
		log.Fatal(err)
	}
	defer file.Close()
	device, err := newFileDevice(file)
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := vhostblk.Serve(ctx, socketPath, device, opts); err != nil && ctx.Err() == nil {
		log.Fatal(err)
	}
}
