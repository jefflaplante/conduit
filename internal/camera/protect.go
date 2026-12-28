package camera

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"conduit/internal/httpsafe"
)

// protect is the UniFi Protect integration API as this package uses it.
// Errors never carry the console's address or the key.
type protect struct {
	base string // <console>/proxy/protect/integration/v1
	key  string
	http *http.Client
}

func (p *protect) do(ctx context.Context, method, path string, body []byte, accept string) (*http.Response, error) {
	ctx, cancel := context.WithTimeout(ctx, nvrTimeout)
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, p.base+path, rd)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("%w: bad request", ErrUpstream)
	}
	req.Header.Set("X-API-KEY", p.key)
	req.Header.Set("Accept", accept)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := p.http.Do(req)
	if err != nil {
		ended := ctx.Err() // before cancel, which would make every failure a cancelled one
		cancel()
		if ended != nil && ended != context.DeadlineExceeded {
			return nil, ended
		}
		if isTimeout(err) {
			return nil, &fault{cause: CauseTimeout, detail: "no answer in time"}
		}
		return nil, &fault{cause: CauseOther, detail: "request failed"}
	}
	resp.Body = &cancelBody{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

type cancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

func statusError(resp *http.Response) error {
	switch code := resp.StatusCode; {
	case code == http.StatusNotFound:
		return ErrNotFound
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return &fault{cause: CauseAuth, status: code, detail: "the API key was refused"}
	case code == http.StatusTooManyRequests:
		return &fault{cause: CauseRateLimited, status: code, detail: "too many requests", retryAfter: retryAfter(resp.Header.Get("Retry-After"), time.Now()), limits: limitHeaders(resp.Header)}
	case code >= 500:
		return &fault{cause: CauseServerError, status: code, detail: "server error"}
	default:
		return &fault{cause: CauseOther, status: code, detail: "unexpected status"}
	}
}

// retryAfter reads a Retry-After header: seconds or a date. 0 is no word.
func retryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return time.Duration(min(n, 3600)) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return 0
}

func (p *protect) cameras(ctx context.Context) ([]Camera, error) {
	resp, err := p.do(ctx, http.MethodGet, "/cameras", nil, "application/json")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, statusError(resp)
	}
	var raw []struct {
		ID       string          `json:"id"`
		Name     json.RawMessage `json:"name"`
		State    string          `json:"state"`
		ModelKey string          `json:"modelKey"`
	}
	if err := json.NewDecoder(httpsafe.LimitReader(resp.Body, httpsafe.APIBodyLimit)).Decode(&raw); err != nil {
		return nil, fmt.Errorf("%w: unreadable camera list", ErrUpstream)
	}
	out := make([]Camera, 0, len(raw))
	for _, c := range raw {
		if !ValidID(c.ID) {
			continue
		}
		name := cleanName(c.Name)
		if name == "" {
			name = c.ID
		}
		out = append(out, Camera{
			ID:     c.ID,
			Name:   name,
			State:  strings.ToLower(c.State),
			Online: strings.EqualFold(c.State, "CONNECTED"),
			Model:  c.ModelKey,
		})
	}
	sort.SliceStable(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out, nil
}

// cleanName reads a camera name: a JSON string, bounded and without
// control characters. Anything else is no name.
func cleanName(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, strings.TrimSpace(s))
	if r := []rune(s); len(r) > 80 {
		s = string(r[:80])
	}
	return s
}

func (p *protect) snapshot(ctx context.Context, id string) ([]byte, error) {
	resp, err := p.do(ctx, http.MethodGet, "/cameras/"+id+"/snapshot", nil, "image/jpeg")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// Whatever the status, it does not say the camera is disconnected:
		// only the camera list does.
		return nil, statusError(resp)
	}
	data, err := httpsafe.ReadLimited(resp.Body, snapshotLimit)
	if err != nil {
		if ctx.Err() == context.Canceled {
			return nil, ctx.Err()
		}
		if isTimeout(err) {
			return nil, &fault{cause: CauseTimeout, detail: "the picture did not arrive in time"}
		}
		return nil, &fault{cause: CauseBadPicture, detail: "unreadable snapshot"}
	}
	// JPEG magic: nothing else is ever passed on as a picture.
	if len(data) < 3 || data[0] != 0xFF || data[1] != 0xD8 || data[2] != 0xFF {
		return nil, &fault{cause: CauseBadPicture, detail: "the snapshot is not a JPEG"}
	}
	return data, nil
}

// streamURL returns the camera's RTSPS address for quality. The NVR keeps
// such streams once made, so one is created only when none exists yet;
// created says so. turn is waited for before each request.
func (p *protect) streamURL(ctx context.Context, id, quality string, turn func(context.Context) error) (url string, created bool, err error) {
	read := func(resp *http.Response) (string, error) {
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return "", statusError(resp)
		}
		var m map[string]*string
		if err := json.NewDecoder(httpsafe.LimitReader(resp.Body, httpsafe.APIBodyLimit)).Decode(&m); err != nil {
			return "", fmt.Errorf("%w: unreadable stream list", ErrUpstream)
		}
		if v := m[quality]; v != nil {
			return *v, nil
		}
		return "", nil
	}
	if err := turn(ctx); err != nil {
		return "", false, err
	}
	resp, err := p.do(ctx, http.MethodGet, "/cameras/"+id+"/rtsps-stream", nil, "application/json")
	if err != nil {
		return "", false, err
	}
	if url, err = read(resp); err != nil {
		return "", false, err
	}
	if url == "" {
		if err := turn(ctx); err != nil {
			return "", false, err
		}
		body, _ := json.Marshal(map[string][]string{"qualities": {quality}})
		resp, err = p.do(ctx, http.MethodPost, "/cameras/"+id+"/rtsps-stream", body, "application/json")
		if err != nil {
			return "", false, err
		}
		if url, err = read(resp); err != nil {
			return "", false, err
		}
		created = true
	}
	if !strings.HasPrefix(url, "rtsps://") && !strings.HasPrefix(url, "rtsp://") {
		return "", false, fmt.Errorf("%w: no stream address for quality %s", ErrUpstream, quality)
	}
	return url, created, nil
}
