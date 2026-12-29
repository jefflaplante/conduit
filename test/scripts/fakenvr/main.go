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
	"math/rand/v2"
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
	clipHigh := flag.String("clip-high", "", "the same for the high quality streams (default: -clip)")
	fps := flag.Int("fps", 0, "frames per second of -clip (default: the built-in clip's)")
	audio := flag.String("audio", "aac", "audio track of every camera: aac, opus, g711 or none")
	count := flag.Int("cameras", 2, "number of cameras")
	limit := flag.Float64("limit", 0, "API requests a second before the fake answers 429 (0: no limit)")
	burst := flag.Int("burst", 3, "how many requests of -limit may come at once")
	hang := flag.Float64("hang", 0, "share of snapshot requests that hang, 0 to 1")
	hangFor := flag.Duration("hang-for", 30*time.Second, "how long a hanging snapshot request is held")
	fail := flag.Float64("fail", 0, "share of snapshot requests answered 500, 0 to 1")
	offline := flag.Int("offline", 0, "how many cameras (the last ones) are disconnected")
	offlineAfter := flag.Duration("offline-after", 0, "disconnect them only after this long")
	detect := flag.Duration("detect", 0, "send a detection of the next camera this often (0: none)")
	detectFor := flag.Duration("detect-for", 20*time.Second, "how long each of them lasts (0: its end is never sent)")
	user := flag.String("user", "", "local user of the unofficial API with recorded video (none: every sign-in is refused)")
	pass := flag.String("pass", "", "that user's password")
	late := flag.Duration("late", 0, "how much later than asked its stills and exports start")
	stillTime := flag.Duration("still-time", 0, "the longest a still of the past takes; the shortest is half of it")
	recorded := flag.Bool("recorded", false, "exports and stills are parts of one recording: the frame of -clip at a moment is that moment's number modulo its length")
	hole := flag.Duration("hole", 0, "with -recorded, 3 minutes are missing this long ago (0: none)")
	oneSize := flag.Bool("one-size", false, "with -recorded, exports come in full size only")
	flag.Parse()

	// Snapshots show the time they were taken, so a client's refresh can
	// be seen.
	opt := cameratest.Options{HTTPAddr: *httpAddr, RTSPAddr: *rtspAddr, FPS: *fps,
		Snapshot:      func(id string) []byte { return clockJPEG(id, time.Now(), 1) },
		SharpSnapshot: func(id string) []byte { return clockJPEG(id, time.Now(), 4) },
		SnapshotAt:    func(id string, at time.Time) []byte { return clockJPEG(id, at, 1) }}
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
	if *clipHigh != "" {
		data, err := os.ReadFile(*clipHigh)
		if err != nil {
			fmt.Fprintln(os.Stderr, "fakenvr:", err)
			os.Exit(1)
		}
		opt.H264High = data
	}
	for i := 1; i <= *count; i++ {
		name := fmt.Sprintf("Camera %d", i)
		if i <= len(places) {
			name = places[i-1]
		}
		opt.Cameras = append(opt.Cameras, cameratest.Camera{ID: fmt.Sprintf("cam%022d", i), Name: name, Online: i <= *count-*offline || *offlineAfter > 0})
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

	footage := cameratest.Footage{Username: *user, Password: *pass, Late: *late, StillTime: stillTook(*stillTime), Events: cameratest.PastEvents(opt.Cameras, 150, 7*time.Minute)}
	if *recorded {
		footage.Recording = &cameratest.Recording{OneSize: *oneSize}
		if *hole > 0 {
			from := time.Now().Add(-*hole)
			footage.Recording.Missing = []cameratest.Period{{From: from, To: from.Add(3 * time.Minute)}}
		}
	}
	nvr.SetFootage(footage)
	nvr.SetRateLimit(*limit, *burst)
	if *hang > 0 || *fail > 0 {
		nvr.SetFaults(func(string) cameratest.Fault {
			switch v := rand.Float64(); {
			case v < *hang:
				return cameratest.Fault{Hang: *hangFor}
			case v < *hang+*fail:
				return cameratest.Fault{Status: 500}
			}
			return cameratest.Fault{}
		})
	}
	if *offlineAfter > 0 {
		time.AfterFunc(*offlineAfter, func() {
			for i := *count - *offline; i < *count; i++ {
				nvr.SetOnline(opt.Cameras[i].ID, false)
			}
		})
	}
	if *detect > 0 {
		go func() {
			kinds := []string{"person", "vehicle", "animal", "package"}
			for i := 0; ; i++ {
				id := nvr.Detect(opt.Cameras[i%*count].ID, kinds[i%len(kinds)], time.Now(), false)
				if *detectFor > 0 {
					time.AfterFunc(*detectFor, func() { nvr.EndDetection(id, time.Now()) })
				}
				time.Sleep(*detect)
			}
		}()
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
	fmt.Printf("fake NVR: %d snapshots, %d requests over the limit\n", nvr.Snapshots.Load(), nvr.RateLimited())
}

// places name the first cameras.
var places = []string{"Front Door", "Driveway", "Backyard", "Garage", "Side Gate", "Porch", "Workshop", "Garden"}

// segments maps a digit to its lit seven-segment bars (a, b, c, d, e, f, g).
var segments = [10]uint8{0x3f, 0x06, 0x5b, 0x4f, 0x66, 0x6d, 0x7d, 0x07, 0x7f, 0x6f}

// tints tell the cameras apart.
var tints = []color.RGBA{{18, 28, 44, 255}, {36, 26, 20, 255}, {20, 40, 26, 255}, {40, 22, 36, 255}, {34, 36, 18, 255}, {18, 38, 40, 255}}

// clockJPEG draws a time as HH:MM:SS in seven-segment digits, with a
// different tint for each camera, scale times as large as a small one.
func clockJPEG(id string, now time.Time, scale int) []byte {
	const w, h = 640, 360
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	tint := color.RGBA{R: 18, G: 28, B: 44, A: 255}
	if len(id) > 0 {
		tint = tints[int(id[len(id)-1])%len(tints)]
	}
	// A sky over a ground, so a tile's gradient and cropping can be judged.
	draw.Draw(img, img.Bounds(), &image.Uniform{C: tint}, image.Point{}, draw.Src)
	for y := 0; y < h*2/5; y++ {
		up := uint8(90 * (h*2/5 - y) / (h * 2 / 5))
		line := color.RGBA{R: tint.R + up/2, G: tint.G + up/2, B: tint.B + up, A: 255}
		draw.Draw(img, image.Rect(0, y, w, y+1), &image.Uniform{C: line}, image.Point{}, draw.Src)
	}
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
	if scale > 1 {
		// The same scene with sharp edges and a fine pattern.
		big := image.NewRGBA(image.Rect(0, 0, w*scale, h*scale))
		for y := range h * scale {
			for x := range w * scale {
				c := img.RGBAAt(x/scale, y/scale)
				if y > h*scale*4/5 && (x/2+y/2)%2 == 0 {
					c.G += 60
				}
				big.SetRGBA(x, y, c)
			}
		}
		img = big
	}
	var buf bytes.Buffer
	_ = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80})
	return buf.Bytes()
}

// stillTook spreads the time a still takes between half of longest and all.
func stillTook(longest time.Duration) func() time.Duration {
	if longest <= 0 {
		return nil
	}
	return func() time.Duration { return longest/2 + rand.N(longest/2) } //nolint:gosec // a test program
}
