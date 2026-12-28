package camera

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg" // the console's stills
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ProbeOptions is what `conduit cameras probe` needs.
type ProbeOptions struct {
	URL         string
	Username    string
	Password    string
	InsecureTLS bool
	CAFile      string
	// Pause between two requests. Default 2 s.
	Pause time.Duration
	// Save is a folder for the stills and clips, "" to keep nothing.
	Save string
	Out  io.Writer
}

const (
	probeStills  = 5
	probeClips   = 3
	probeClip    = 10 * time.Second
	probeDay     = 24 * time.Hour
	probeSettled = 2 * time.Minute // younger than this may not be written yet
	eventPage    = 100
	eventPages   = 4
)

// errLimited ends a probe: the console asked for fewer requests.
var errLimited = errors.New("the console answered 429 (too many requests); stopped, try again later")

type probe struct {
	api   *privateAPI
	opt   ProbeOptions
	out   io.Writer
	cams  []probeCamera
	began time.Time
	last  time.Time
	// The first export that came, and what it is of.
	first   []byte
	firstAt moment
}

type probeCamera struct {
	ID          string         `json:"id"`
	Name        string         `json:"name"`
	IsConnected bool           `json:"isConnected"`
	State       string         `json:"state"`
	VideoCodec  string         `json:"videoCodec"`
	Channels    []probeChannel `json:"channels"`
	Recording   struct {
		Mode string `json:"mode"`
	} `json:"recordingSettings"`
	Stats struct {
		Video struct {
			Start *float64 `json:"recordingStart"`
		} `json:"video"`
	} `json:"stats"`
}

type probeChannel struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

type probeEvent struct {
	ID     string   `json:"id"`
	Type   string   `json:"type"`
	Camera string   `json:"camera"`
	Start  float64  `json:"start"`
	End    *float64 `json:"end"`
}

// moment is a time to ask one camera about.
type moment struct {
	cam int // index in probe.cams
	at  time.Time
}

// Probe signs in to the console with a local user and measures, with a few
// spaced requests that only read, what its unofficial API gives for recorded
// video. The report names no camera, address or token. An error means that
// it could not finish; what it measured until then is written.
func Probe(ctx context.Context, opt ProbeOptions) error {
	if strings.TrimSpace(opt.Username) == "" || opt.Password == "" {
		return errors.New("cameras.username and cameras.password are needed: a local, view-only user of the console, the password as a reference like \"${UNVR_PASSWORD}\" to a variable that is set")
	}
	api, err := newPrivateAPI(opt.URL, opt.InsecureTLS, opt.CAFile)
	if err != nil {
		return err
	}
	defer api.close()
	if opt.Pause <= 0 {
		opt.Pause = 2 * time.Second
	}
	if opt.Out == nil {
		opt.Out = io.Discard
	}
	p := &probe{api: api, opt: opt, out: opt.Out, began: time.Now()}
	if opt.InsecureTLS {
		p.line("The console's certificate is not checked (cameras.insecure_tls).")
	}
	err = p.run(ctx)
	p.line("")
	p.line("Requests sent: %d, in %s.", api.requests, seconds(time.Since(p.began)))
	if opt.Save == "" {
		p.line("Nothing was written to disk.")
	}
	return err
}

func (p *probe) line(format string, args ...any) { fmt.Fprintf(p.out, format+"\n", args...) }

func (p *probe) run(ctx context.Context) error {
	a, err := p.api.login(ctx, p.opt.Username, p.opt.Password)
	if err != nil {
		return err
	}
	p.last = time.Now()
	p.line("Sign-in: %s", measured(a))
	if err := p.cameras(ctx); err != nil {
		return err
	}
	events, err := p.events(ctx)
	if err != nil {
		return err
	}
	moments := p.moments(events)
	if len(moments) == 0 {
		p.line("")
		p.line("No connected camera, so no stills or exports were asked for.")
		return nil
	}
	if err := p.stills(ctx, spread(moments, probeStills)); err != nil {
		return err
	}
	if err := p.clips(ctx, spread(moments, probeClips)); err != nil {
		return err
	}
	return p.more(ctx, events)
}

// more tries what playback and scrubbing could gain from: how the next export
// joins the first one, a smaller size, a time-lapse and the console's own
// picture of an event.
func (p *probe) more(ctx context.Context, events []probeEvent) error {
	p.line("")
	p.line("For playback:")
	if p.first != nil {
		at := p.firstAt.at
		cam := url.Values{"camera": {p.cams[p.firstAt.cam].ID}, "channel": {"0"}}
		with := func(channel string, from, to time.Time) url.Values {
			return url.Values{"camera": cam["camera"], "channel": {channel}, "start": {queryTime(from)}, "end": {queryTime(to)}}
		}
		a, text, err := p.get(ctx, "video/export", with("0", at.Add(probeClip), at.Add(2*probeClip)), clipLimit)
		if err != nil {
			return err
		}
		if a.Status == http.StatusOK {
			text += ", " + joinOf(p.first, a.Body)
		}
		p.line("  the 10 s after the first export: %s", text)
		a, text, err = p.get(ctx, "video/export", with("1", at, at.Add(probeClip)), clipLimit)
		if err != nil {
			return err
		}
		p.line("  the first export in a smaller size: %s%s", text, p.film(a, "small.mp4"))
		lapse := with("0", at, at.Add(10*time.Minute))
		lapse.Set("fps", "4")
		lapse.Set("type", "timelapse")
		a, text, err = p.get(ctx, "video/export", lapse, clipLimit)
		if err != nil {
			return err
		}
		p.line("  10 minutes as a time-lapse: %s%s", text, p.film(a, "timelapse.mp4"))
	}
	for _, e := range events {
		if e.End == nil || !ValidID(e.ID) || strings.EqualFold(e.Type, "motion") {
			continue
		}
		a, text, err := p.get(ctx, "events/"+url.PathEscape(e.ID)+"/thumbnail", nil, pictureLimit)
		if err != nil {
			return err
		}
		if cfg, kind, err := image.DecodeConfig(bytes.NewReader(a.Body)); err == nil && a.Status == http.StatusOK {
			text += fmt.Sprintf(", %s %dx%d", strings.ToUpper(kind), cfg.Width, cfg.Height) + p.save("thumbnail.jpg", a.Body)
		}
		p.line("  the picture of a detection: %s", text)
		break
	}
	return nil
}

func (p *probe) film(a answer, name string) string {
	if a.Status != http.StatusOK {
		return ""
	}
	clip, err := readClip(a.Body)
	if err != nil {
		return ", " + err.Error()
	}
	return describe(clip) + p.save(name, a.Body)
}

// joinOf says how two exports in a row fit, which is what playback goes by
// (join.go).
func joinOf(one, two []byte) string {
	a, err1 := readMovie(bytes.NewReader(one), int64(len(one)))
	b, err2 := readMovie(bytes.NewReader(two), int64(len(two)))
	if err1 != nil || err2 != nil {
		return "not readable for playback"
	}
	if !sameParams(a.video, b.video) {
		return "of another format than the first"
	}
	sa, err1 := sumsOf(a)
	sb, err2 := sumsOf(b)
	if err1 != nil || err2 != nil {
		return "not readable for playback"
	}
	last := a.video.samples[len(a.video.samples)-1]
	t := &track{have: true, file: a.video, sums: sa, end: last.at + last.last}
	n, _, found := t.overlap(b.video, sb)
	extra := func(m *movie) string { return seconds(m.video.length() - probeClip) }
	if !found {
		return fmt.Sprintf("repeats none of the first's pictures (they are %s and %s longer than asked)", extra(a), extra(b))
	}
	repeated := b.video.length()
	if n < len(b.video.samples) {
		repeated = b.video.dur(b.video.samples[n].at - b.video.samples[0].at)
	}
	return fmt.Sprintf("repeats the first's last %s (they are %s and %s longer than asked)", seconds(repeated), extra(a), extra(b))
}

// get waits its turn, then asks. Only a failure that makes going on useless
// is an error; any other is told in the text returned for the report.
func (p *probe) get(ctx context.Context, path string, query url.Values, limit int64) (answer, string, error) {
	select {
	case <-ctx.Done():
		return answer{}, "", ctx.Err()
	case <-time.After(time.Until(p.last.Add(p.opt.Pause))):
	}
	a, err := p.api.get(ctx, path, query, limit)
	p.last = time.Now()
	switch {
	case ctx.Err() != nil:
		return a, "", ctx.Err()
	case err != nil:
		return a, err.Error(), nil
	case a.Status == http.StatusTooManyRequests:
		return a, "", errLimited
	}
	text := measured(a)
	switch a.Status {
	case http.StatusUnauthorized, http.StatusForbidden:
		text += ", refused: the user may lack the right to see recordings"
	case http.StatusNotFound:
		text += ", nothing there"
	}
	return a, text, nil
}

func (p *probe) cameras(ctx context.Context) error {
	a, text, err := p.get(ctx, "cameras", nil, jsonLimit)
	if err != nil {
		return err
	}
	p.line("Cameras: %s", text)
	if a.Status != http.StatusOK || json.Unmarshal(a.Body, &p.cams) != nil {
		p.cams = nil
		return errors.New("the console gave no list of cameras")
	}
	kept := p.cams[:0]
	for _, c := range p.cams {
		if ValidID(c.ID) {
			kept = append(kept, c)
		}
	}
	p.cams = kept
	// The order of Aegis and of GET /api/cameras: by name.
	sort.SliceStable(p.cams, func(i, j int) bool {
		a, b := strings.ToLower(p.cams[i].Name), strings.ToLower(p.cams[j].Name)
		if a != b {
			return a < b
		}
		return p.cams[i].ID < p.cams[j].ID
	})
	for i, c := range p.cams {
		parts := []string{"not connected"}
		if c.connected() {
			parts[0] = "connected"
		}
		if v := plainWord(c.VideoCodec); v != "" {
			parts = append(parts, v)
		}
		if len(c.Channels) > 0 && c.Channels[0].Width > 0 {
			parts = append(parts, fmt.Sprintf("%dx%d", c.Channels[0].Width, c.Channels[0].Height))
		}
		if v := plainWord(c.Recording.Mode); v != "" {
			parts = append(parts, "records: "+v)
		}
		if c.Stats.Video.Start != nil && *c.Stats.Video.Start > 0 {
			parts = append(parts, "oldest recording "+ago(p.began, clock(*c.Stats.Video.Start)))
		}
		p.line("  camera %d: %s", i+1, strings.Join(parts, ", "))
	}
	return nil
}

func (c probeCamera) connected() bool {
	return c.IsConnected || strings.EqualFold(c.State, "CONNECTED")
}

// events asks for the last 24 hours, newest first, a page at a time. The
// order is set because uiprotect found the other one to lose events when
// no types are given.
func (p *probe) events(ctx context.Context) ([]probeEvent, error) {
	p.line("")
	p.line("Events of the last 24 h, in pages of %d:", eventPage)
	from := p.began.Add(-probeDay)
	var all []probeEvent
	more := false
	for page := range eventPages {
		a, text, err := p.get(ctx, "events", url.Values{
			"start": {queryTime(from)}, "end": {queryTime(p.began)}, "orderDirection": {"DESC"}, "withoutDescriptions": {"true"},
			"limit": {strconv.Itoa(eventPage)}, "offset": {strconv.Itoa(page * eventPage)},
		}, jsonLimit)
		if err != nil {
			return nil, err
		}
		var got []probeEvent
		if a.Status == http.StatusOK && json.Unmarshal(a.Body, &got) != nil {
			text += ", unreadable"
		}
		p.line("  page %d: %s, %d events", page+1, text, len(got))
		all = append(all, got...)
		more = len(got) >= eventPage
		if !more {
			break
		}
	}
	kinds, cams := map[string]int{}, map[string]int{}
	for _, e := range all {
		kinds[plainWord(e.Type)]++
		if i := p.index(e.Camera); i >= 0 {
			cams[fmt.Sprintf("camera %d", i+1)]++
		}
	}
	if len(all) > 0 {
		p.line("  by type: %s", counts(kinds))
		p.line("  by camera: %s", counts(cams))
	}
	if more {
		p.line("  there are more; not asked for")
	}
	return all, nil
}

func (p *probe) index(id string) int {
	for i, c := range p.cams {
		if c.ID == id && id != "" {
			return i
		}
	}
	return -1
}

// moments are the starts of events, newest first: a camera that records
// only then has video there. Without enough of them, fixed times ago.
func (p *probe) moments(events []probeEvent) []moment {
	var out []moment
	for _, e := range events {
		at := clock(e.Start)
		if i := p.index(e.Camera); i >= 0 && p.cams[i].connected() && at.Before(p.began.Add(-probeSettled)) && at.After(p.began.Add(-probeDay)) {
			out = append(out, moment{cam: i, at: at})
		}
	}
	if len(out) >= probeStills {
		return out
	}
	var on []int
	for i, c := range p.cams {
		if c.connected() {
			on = append(on, i)
		}
	}
	if len(on) == 0 {
		return out
	}
	for i, back := range []time.Duration{10 * time.Minute, time.Hour, 4 * time.Hour, 12 * time.Hour, 23 * time.Hour} {
		out = append(out, moment{cam: on[i%len(on)], at: p.began.Add(-back).Truncate(time.Second)})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].at.After(out[j].at) })
	return out
}

// spread picks n of all, evenly from the first to the last.
func spread(all []moment, n int) []moment {
	if len(all) <= n {
		return all
	}
	out := make([]moment, 0, n)
	for i := range n {
		out = append(out, all[i*(len(all)-1)/(n-1)])
	}
	return out
}

func (p *probe) stills(ctx context.Context, moments []moment) error {
	p.line("")
	p.line("Past stills:")
	for i, m := range moments {
		a, text, err := p.get(ctx, "cameras/"+url.PathEscape(p.cams[m.cam].ID)+"/recording-snapshot", url.Values{"ts": {queryTime(m.at)}}, pictureLimit)
		if err != nil {
			return err
		}
		if a.Status == http.StatusOK {
			cfg, kind, err := image.DecodeConfig(bytes.NewReader(a.Body))
			if err != nil {
				text += ", not a picture this command can read"
			} else {
				text += fmt.Sprintf(", %s %dx%d", strings.ToUpper(kind), cfg.Width, cfg.Height)
				made, _ := http.ParseTime(a.Header.Get("Last-Modified"))
				text += ", " + offset(m.at, made, "taken") + p.save(fmt.Sprintf("still-%d.jpg", i+1), a.Body)
			}
		}
		p.line("  %s: %s", p.asked(m), text)
	}
	return nil
}

func (p *probe) clips(ctx context.Context, moments []moment) error {
	p.line("")
	p.line("Exports of %s:", seconds(probeClip))
	for i, m := range moments {
		a, text, err := p.get(ctx, "video/export", url.Values{
			"camera": {p.cams[m.cam].ID}, "channel": {"0"},
			"start": {queryTime(m.at)}, "end": {queryTime(m.at.Add(probeClip))},
		}, clipLimit)
		if err != nil {
			return err
		}
		if a.Status == http.StatusOK {
			if p.first == nil {
				p.first, p.firstAt = a.Body, m
			}
			clip, err := readClip(a.Body)
			switch {
			case err != nil:
				text += ", " + err.Error()
			default:
				text += describe(clip) + ", " + offset(m.at, clip.Made, "starts") + p.save(fmt.Sprintf("clip-%d.mp4", i+1), a.Body)
			}
		}
		p.line("  %s: %s", p.asked(m), text)
	}
	return nil
}

func describe(c clipInfo) string {
	text := ", no video track"
	if c.Codec != "" {
		text = fmt.Sprintf(", %s %dx%d", c.Codec, c.Width, c.Height)
	}
	if c.Audio != "" {
		text += " with " + c.Audio + " sound"
	}
	if c.Length > 0 {
		text += ", " + seconds(c.Length) + " long"
	} else {
		text += ", length not stated"
	}
	if c.IndexFirst {
		return text + ", index first"
	}
	return text + ", index last"
}

// asked says which camera and time a measurement is about. The clock is
// there to compare with the one in the picture.
func (p *probe) asked(m moment) string {
	return fmt.Sprintf("camera %d, %s (%s)", m.cam+1, m.at.Local().Format("Jan 2 15:04:05"), ago(p.began, m.at))
}

// offset compares the time a file states with the one asked for. Files
// state whole seconds. A time
// far from it is that of the export, not of the recording.
func offset(asked, made time.Time, verb string) string {
	d := made.Sub(asked)
	if made.IsZero() || d < -time.Minute || d > time.Minute {
		return "offset not stated"
	}
	return fmt.Sprintf("%s about %+.0f s from the time asked for", verb, d.Seconds())
}

func (p *probe) save(name string, data []byte) string {
	if p.opt.Save == "" {
		return ""
	}
	// Never over a file that is there.
	f, err := os.OpenFile(filepath.Join(p.opt.Save, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return ", not saved (" + name + " exists or cannot be written)"
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err != nil || cerr != nil {
		return ", not saved completely"
	}
	return ", saved as " + name
}

func measured(a answer) string {
	text := fmt.Sprintf("%d, first byte %s, total %s, %s", a.Status, seconds(a.FirstByte), seconds(a.Total), size(len(a.Body)))
	if a.Cut {
		text += " (cut off there)"
	}
	return text
}

func seconds(d time.Duration) string { return fmt.Sprintf("%.2f s", d.Seconds()) }

func size(n int) string {
	if n < 1<<20 {
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
}

func clock(ms float64) time.Time { return time.UnixMilli(int64(ms)) }

func ago(now, t time.Time) string {
	d := now.Sub(t)
	if d >= 48*time.Hour {
		return fmt.Sprintf("%d days ago", int(d.Hours()/24))
	}
	if d >= time.Hour {
		return fmt.Sprintf("%dh%02dm ago", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%dm ago", int(d.Minutes()))
}

func counts(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if m[keys[i]] != m[keys[j]] {
			return m[keys[i]] > m[keys[j]]
		}
		return keys[i] < keys[j]
	})
	for i, k := range keys {
		keys[i] = fmt.Sprintf("%s %d", k, m[k])
	}
	return strings.Join(keys, ", ")
}
