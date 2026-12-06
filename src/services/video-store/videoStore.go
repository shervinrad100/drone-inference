package main

// video-store will be the first service on platform.Run (see internal/platform/README.md). Run
// reads the config, sets up the logger and registers the service, so main will only hand Run this
// service's own job: accepting connections and writing their frames to StorageDestination.

import (
	"fmt"
)

type StorageDestination struct{}

func (storage *StorageDestination) Write(p []byte) (n int, err error) {
	// TODO think about API design 1. primitive 2. Low level 3. High level with nested calls from prim -> HL
	// TODO handle the building of video and saving it to file
	fmt.Printf("%d bytes written to storage\n", len(p))
	return len(p), nil
}

func main() {
	// platform.Run goes here once it exists
}
