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
	"bytes"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"os"
	"os/signal"
	"syscall"
	"time"

	"conduit/internal/camera/cameratest"
)

func main() {
	httpAddr := flag.String("http", "127.0.0.1:19443", "address of the integration API")
	rtspAddr := flag.String("rtsp", "127.0.0.1:19441", "address of the RTSPS server")
	clip := flag.String("clip", "", "Annex B H.264 file to loop instead of the built-in clip")
	fps := flag.Int("fps", 0, "frames per second of -clip (default: the built-in clip's)")
	audio := flag.String("audio", "aac", "audio track of every camera: aac, opus, g711 or none")
	flag.Parse()

	// Snapshots show the time they were taken, so a client's refresh can
	// be seen.
	opt := cameratest.Options{HTTPAddr: *httpAddr, RTSPAddr: *rtspAddr, FPS: *fps, Snapshot: clockJPEG}
	switch *audio {
	case "aac":
		opt.Audio = cameratest.AudioAAC
	case "opus":
		opt.Audio = cameratest.AudioOpus
	case "g711":
		opt.Audio = cameratest.AudioG711
	case "none":
		opt.Audio = cameratest.AudioNone
	default:
		fmt.Fprintln(os.Stderr, "fakenvr: -audio must be aac, opus, g711 or none")
		os.Exit(2)
	}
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
	// The clip plays from its first frame from now on, whoever watches:
	// frame n of the clip is sent at this time plus n/fps (modulo its
	// length), which is what a latency measurement needs.
	fmt.Printf("fake NVR: playing since %s\n", time.Now().Format(time.RFC3339Nano))
	fmt.Printf("fake NVR: url %s  api key %s  rtsps %s\n", nvr.URL, nvr.APIKey, nvr.RTSPAddr())

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
}

// segments maps a digit to its lit seven-segment bars (a, b, c, d, e, f, g).
var segments = [10]uint8{0x3f, 0x06, 0x5b, 0x4f, 0x66, 0x6d, 0x7d, 0x07, 0x7f, 0x6f}

// clockJPEG draws the wall clock time as HH:MM:SS in seven-segment digits,
// with a different tint for each camera.
func clockJPEG(id string) []byte {
	const w, h = 640, 360
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	tint := color.RGBA{R: 18, G: 28, B: 44, A: 255}
	if len(id) > 0 && id[len(id)-1]%2 == 0 {
		tint = color.RGBA{R: 36, G: 26, B: 20, A: 255}
	}
	draw.Draw(img, img.Bounds(), &image.Uniform{C: tint}, image.Point{}, draw.Src)
	lit := &image.Uniform{C: color.RGBA{R: 120, G: 220, B: 255, A: 255}}
	bar := func(x, y, bw, bh int) {
		draw.Draw(img, image.Rect(x, y, x+bw, y+bh), lit, image.Point{}, draw.Src)
	}
	const dw, dh, t = 60, 120, 12
	digit := func(x, y, d int) {
		s := segments[d]
		if s&0x01 != 0 {
			bar(x, y, dw, t)
		}
		if s&0x02 != 0 {
			bar(x+dw-t, y, t, dh/2)
		}
		if s&0x04 != 0 {
			bar(x+dw-t, y+dh/2, t, dh/2)
		}
		if s&0x08 != 0 {
			bar(x, y+dh-t, dw, t)
		}
		if s&0x10 != 0 {
			bar(x, y+dh/2, t, dh/2)
		}
		if s&0x20 != 0 {
			bar(x, y, t, dh/2)
		}
		if s&0x40 != 0 {
			bar(x, y+dh/2-t/2, dw, t)
		}
	}
	now := time.Now()
	parts := []int{now.Hour(), now.Minute(), now.Second()}
	x, y := 60, (h-dh)/2
	for i, v := range parts {
		digit(x, y, v/10)
		digit(x+dw+16, y, v%10)
		x += 2*dw + 16
		if i < len(parts)-1 {
			bar(x+14, y+dh/3, t, t)
			bar(x+14, y+2*dh/3, t, t)
			x += 40
		}
	}
	var buf bytes.Buffer
	_ = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80})
	return buf.Bytes()
}
