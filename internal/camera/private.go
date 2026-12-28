package camera

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The console's own API, the one its web page uses. It is not documented
// and may change with any update. The integration API (protect.go) has no
// recorded video, this one does. Recorded video (footage.go) and the probe
// (probe.go) use it, and only to read.
//
// Checked in December 2026 against the source of two open clients,
// uilibs/uiprotect (Python) and hjdhjd/unifi-protect (TypeScript):
//
//	both       POST /api/auth/login with username, password and rememberMe;
//	           the answer's cookie and X-CSRF-Token go with every request
//	both       GET /proxy/protect/api/cameras
//	uiprotect  GET .../events            start, end, limit, offset, orderDirection
//	uiprotect  GET .../events/<id>/thumbnail
//	uiprotect  GET .../cameras/<id>/recording-snapshot   ts
//	uiprotect  GET .../video/export      camera, start, end, channel
//
// All times are milliseconds. Not confirmed by either: how near a still or
// an export is to the time asked for (uiprotect says "a few seconds"),
// whether an export's creation time is that of the recording, and which
// rights a view-only user needs for each.
type privateAPI struct {
	base string // the console's address
	http *http.Client

	mu       sync.Mutex
	cookies  map[string]string
	csrf     string
	session  int // counts sessions, so late answers of an old one are told apart
	requests int
}

const (
	privateTimeout = 60 * time.Second
	jsonLimit      = 32 << 20
	pictureLimit   = 32 << 20
	clipLimit      = 256 << 20
)

// answer is one measured request.
type answer struct {
	Status    int
	FirstByte time.Duration // until the first byte of the body
	Total     time.Duration
	Body      []byte
	Cut       bool // the body was longer than the limit
	Header    http.Header
}

func newPrivateAPI(address string, insecure bool, caFile string) (*privateAPI, error) {
	base := strings.TrimRight(strings.TrimSpace(address), "/")
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return nil, errors.New("cameras: url is not an address")
	}
	// A password must not cross a network in the clear.
	if ip := net.ParseIP(u.Hostname()); u.Scheme != "https" && (ip == nil || !ip.IsLoopback()) {
		return nil, errors.New("cameras: url must start with https:// to sign in with a password")
	}
	cfg, err := consoleTLS(insecure, caFile)
	if err != nil {
		return nil, err
	}
	return &privateAPI{
		base:    base,
		cookies: map[string]string{},
		http: &http.Client{
			Timeout:   privateTimeout,
			Transport: &http.Transport{TLSClientConfig: cfg, MaxIdleConnsPerHost: 3, IdleConnTimeout: 60 * time.Second},
			// A redirect elsewhere would carry the session along.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// forget drops the session.
func (p *privateAPI) forget() {
	p.mu.Lock()
	p.cookies, p.csrf = map[string]string{}, ""
	p.session++
	p.mu.Unlock()
}

func (p *privateAPI) close() { p.http.CloseIdleConnections() }

// do sends one request and reads its answer, to file when there is one and
// the answer is good. Errors never carry the console's address.
func (p *privateAPI) do(ctx context.Context, method, path string, query url.Values, body []byte, limit int64, file *os.File) (answer, error) {
	var a answer
	target := p.base + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, rd)
	if err != nil {
		return a, errors.New("bad request")
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	p.mu.Lock()
	for name, value := range p.cookies {
		req.AddCookie(&http.Cookie{Name: name, Value: value})
	}
	if p.csrf != "" {
		req.Header.Set("X-CSRF-Token", p.csrf)
	}
	p.requests++
	session := p.session
	p.mu.Unlock()
	began := time.Now()
	resp, err := p.http.Do(req)
	if err != nil {
		return a, plainFailure(ctx, err)
	}
	defer resp.Body.Close()
	a.Status, a.Header = resp.StatusCode, resp.Header
	p.keepSession(resp, session)
	first := make([]byte, 1)
	n, err := io.ReadFull(resp.Body, first)
	a.FirstByte = time.Since(began)
	if err == nil {
		var rest []byte
		if file != nil && a.Status == http.StatusOK {
			var wrote int64
			if _, err = file.Write(first); err == nil {
				wrote, err = io.Copy(file, io.LimitReader(resp.Body, limit))
			}
			a.Cut, a.Total = wrote == limit, time.Since(began)
			if err != nil {
				return a, plainFailure(ctx, err)
			}
			return a, nil
		}
		rest, err = io.ReadAll(io.LimitReader(resp.Body, limit))
		a.Body = append(first[:n], rest...)
		a.Cut = int64(len(rest)) == limit
	} else if errors.Is(err, io.EOF) {
		err = nil // an empty answer
	}
	a.Total = time.Since(began)
	if err != nil {
		return a, plainFailure(ctx, err)
	}
	return a, nil
}

// keepSession takes over what an answer says about the session, unless the
// request was made in one that has been replaced since.
func (p *privateAPI) keepSession(resp *http.Response, session int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.session != session {
		return
	}
	for _, c := range resp.Cookies() {
		if c.Value != "" {
			p.cookies[c.Name] = c.Value
		}
	}
	for _, h := range []string{"X-CSRF-Token", "X-Updated-CSRF-Token"} {
		if v := resp.Header.Get(h); v != "" {
			p.csrf = v
		}
	}
}

func (p *privateAPI) get(ctx context.Context, path string, query url.Values, limit int64) (answer, error) {
	return p.getInto(ctx, path, query, limit, nil)
}

func (p *privateAPI) getInto(ctx context.Context, path string, query url.Values, limit int64, file *os.File) (answer, error) {
	return p.do(ctx, http.MethodGet, "/proxy/protect/api/"+path, query, nil, limit, file)
}

// plainFailure says why a request failed, without an address.
func plainFailure(ctx context.Context, err error) error {
	var unknown x509.UnknownAuthorityError
	var host x509.HostnameError
	var invalid x509.CertificateInvalidError
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case isTimeout(err):
		return errors.New("no answer in time")
	case errors.As(err, &unknown), errors.As(err, &host), errors.As(err, &invalid):
		return errors.New("the console's certificate is not trusted (cameras.ca_file or cameras.insecure_tls)")
	default:
		return errors.New("the connection failed")
	}
}

// refusals says what the console's reasons for refusing a sign-in mean.
var refusals = map[string]string{
	"AUTHENTICATION_FAILED_ACCOUNT_LOCKED":            "the account is locked for now",
	"AUTHENTICATION_FAILED_INVALID_CREDENTIALS":       "the username or the password is wrong",
	"AUTHENTICATION_FAILED_USER_INVALID_PERMISSION":   "the user may not use this console",
	"AUTHENTICATION_FAILED_ACCOUNT_NOT_EXIST_LOCALLY": "the user does not exist on this console",
	"AUTHENTICATION_FAILED_USER_IS_DEACTIVATED":       "the user is deactivated",
	"MFA_AUTH_REQUIRED":                               "the user needs a second factor; use a local user without one",
}

// login signs in once. A refusal is not tried again: the console locks an
// account after a few.
func (p *privateAPI) login(ctx context.Context, username, password string) (answer, error) {
	body, err := json.Marshal(map[string]any{"username": username, "password": password, "rememberMe": false, "token": ""})
	if err != nil {
		return answer{}, errors.New("bad request")
	}
	a, err := p.do(ctx, http.MethodPost, "/api/auth/login", nil, body, jsonLimit, nil)
	if err != nil {
		return a, err
	}
	if a.Status != http.StatusOK {
		var why struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(a.Body, &why)
		if text := refusals[why.Code]; text != "" {
			return a, fmt.Errorf("sign-in refused (%d): %s", a.Status, text)
		}
		return a, fmt.Errorf("sign-in refused (%d)", a.Status)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.cookies) == 0 {
		return a, errors.New("signed in, but the console sent no session")
	}
	return a, nil
}

func queryTime(t time.Time) string { return strconv.FormatInt(t.UnixMilli(), 10) }
