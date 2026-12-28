//go:build manual && with_unifi

// Command livestart serves the live streams of a fake NVR as the gateway
// does, without a gateway around it, to measure how long a player waits:
//
//	go run -tags "manual with_unifi" ./test/scripts/livestart -clip medium.h264 -clip-high high.h264 -fps 15
//
// A player opens http://127.0.0.1:19500/<camera 0-9>/<quality>/index.m3u8. How
// long the parts of a start took is in the log lines.
package main

import (
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"conduit/internal/camera"
	"conduit/internal/camera/cameratest"
)

func main() {
	clip := flag.String("clip", "", "Annex B H.264 file of the medium stream (default: the built-in clip)")
	high := flag.String("clip-high", "", "the same for the high stream")
	fps := flag.Int("fps", 15, "frames per second of both")
	addr := flag.String("http", "127.0.0.1:19500", "where to serve")
	idle := flag.Duration("idle", 2*time.Second, "how long a stream nobody asks for goes on")
	delay := flag.Duration("delay", 0, "added to every answer, as a slow link would")
	flag.Parse()
	opt := cameratest.Options{}
	for path, to := range map[string]*[]byte{*clip: &opt.H264, *high: &opt.H264High} {
		if path == "" {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			fail(err)
		}
		*to, opt.FPS = data, *fps
	}
	for i := range 10 {
		opt.Cameras = append(opt.Cameras, cameratest.Camera{ID: fmt.Sprintf("cam%d", i), Name: fmt.Sprintf("Camera %d", i), Online: true})
	}
	nvr, err := cameratest.Start(opt)
	if err != nil {
		fail(err)
	}
	defer nvr.Close()
	svc, err := camera.New(camera.Options{URL: nvr.URL, APIKey: nvr.APIKey, InsecureTLS: true, MaxStreams: camera.MaxStreamsLimit, IdleTimeout: *idle,
		Logger: slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	if err != nil {
		fail(err)
	}
	defer svc.Close()
	fail(http.ListenAndServe(*addr, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(parts) != 3 {
			http.NotFound(w, r)
			return
		}
		r.URL.Path = "/" + parts[2]
		began := time.Now()
		time.Sleep(*delay)
		svc.ServeLive(w, r, "cam"+parts[0], parts[1])
		slog.Debug("asked", "file", parts[2], "took", time.Since(began).Round(time.Millisecond))
	})))
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "livestart:", err)
	os.Exit(1)
}
