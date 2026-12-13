//go:build manual && with_unifi

// Command fakenvr runs the fake UniFi Protect NVR of internal/camera/cameratest
// until interrupted, for trying the camera relay and a client end to end
// without a real console:
//
//	go run -tags "manual with_unifi" ./test/scripts/fakenvr -http 127.0.0.1:19443 -rtsp 127.0.0.1:19441
//
// Point a test config's cameras section at the printed address with the
// printed key and insecure_tls true (the certificate is self-signed).
package main

import (
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"conduit/internal/camera/cameratest"
)

func main() {
	httpAddr := flag.String("http", "127.0.0.1:19443", "address of the integration API")
	rtspAddr := flag.String("rtsp", "127.0.0.1:19441", "address of the RTSPS server")
	clip := flag.String("clip", "", "Annex B H.264 file to loop instead of the built-in clip")
	fps := flag.Int("fps", 0, "frames per second of -clip (default: the built-in clip's)")
	flag.Parse()

	opt := cameratest.Options{HTTPAddr: *httpAddr, RTSPAddr: *rtspAddr, FPS: *fps}
	if *clip != "" {
		data, err := os.ReadFile(*clip)
		if err != nil {
			fmt.Fprintln(os.Stderr, "fakenvr:", err)
			os.Exit(1)
		}
		opt.H264 = data
	}
	nvr, err := cameratest.Start(opt)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fakenvr:", err)
		os.Exit(1)
	}
	defer nvr.Close()
	fmt.Printf("fake NVR: url %s  api key %s  rtsps %s\n", nvr.URL, nvr.APIKey, nvr.RTSPAddr())

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
}
