package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
)

type StorageDestination struct{}

func (storage *StorageDestination) Write(p []byte) (n int, err error) {
	// TODO handle the building of video and saving it to file
	fmt.Printf("%d bytes written to storage\n", len(p))
	return len(p), nil
}

// serveVideoStore is video-store's own job: the platform.ServiceApp that platform.Run calls.
func serveVideoStore(ctx context.Context, listener net.Listener) error {
	for {
		conn, err := listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				slog.Info("Listener closed, no longer accepting connections")
				return nil
			}
			slog.Error("Failed to accept connection.", "err", err)
			continue
		}
		slog.Info("[+] New connection.", "remote.address", conn.RemoteAddr().String())
		conn.Close()
	}
}

func main() {
	// TODO platform.Run(serveVideoStore)
}
