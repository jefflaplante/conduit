package haclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"conduit/internal/entities/ha"
	"conduit/internal/httpsafe"
)

// CallService implements ha.Caller. While the WebSocket session is up the
// call goes over it (HA answers a failed call there with a structured
// error, which is how a rejected alarm code is recognized); otherwise it
// is POST {url}/api/services/{domain}/{service}. Either way it is bounded
// by a 5 s timeout and never retried (a retry could switch a device
// twice). Errors are *ha.CallError. The request body is never logged and
// no error carries HA's answer text.
func (c *Client) CallService(ctx context.Context, domain, service string, data map[string]any) error {
	if !validName(domain) || !validName(service) {
		return &ha.CallError{Kind: ha.KindNotFound}
	}
	ctx, cancel := context.WithTimeout(ctx, c.t.callTimeout)
	defer cancel()
	path := "/api/services/" + domain + "/" + service
	var err error
	via := "rest"
	if s := c.live(); s != nil {
		via = "websocket"
		err = s.callService(ctx, domain, service, data)
	} else {
		err = c.restCall(ctx, path, data)
	}
	var ce *ha.CallError
	if errors.As(err, &ce) {
		c.log.Warn("home assistant service call failed", "path", path, "via", via, "status", ce.Status, "kind", ce.Kind.String())
	} else if err == nil {
		c.log.Debug("home assistant service call", "path", path, "via", via)
	}
	return err
}

func (c *Client) restCall(ctx context.Context, path string, data map[string]any) error {
	body, err := json.Marshal(data)
	if err != nil {
		return &ha.CallError{Kind: ha.KindFailed}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(body))
	if err != nil {
		return &ha.CallError{Kind: ha.KindFailed}
	}
	req.Header.Set("Content-Type", "application/json")
	c.authorize(req)
	resp, err := c.http.Do(req)
	if err != nil {
		return &ha.CallError{Kind: netKind(ctx, err)}
	}
	defer resp.Body.Close()
	// Bounded: only needed to classify, then dropped.
	text, _ := httpsafe.ReadLimited(resp.Body, httpsafe.ErrorBodyLimit)
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated {
		return nil
	}
	return &ha.CallError{Status: resp.StatusCode, Kind: statusKind(resp.StatusCode, string(text))}
}

// statusKind classifies a REST answer.
func statusKind(status int, body string) ha.ErrorKind {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return ha.KindUnauthorized
	case http.StatusNotFound:
		return ha.KindNotFound
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return ha.KindUnavailable
	case http.StatusBadRequest, http.StatusInternalServerError:
		if mentionsWrongCode(body) {
			return ha.KindWrongCode
		}
	}
	return ha.KindFailed
}

// mentionsWrongCode reports whether HA's error text says an alarm code was
// rejected. What is matched, case-insensitively: the translation key
// "invalid_code" (HA's alarm integrations, e.g. manual, raise
// ServiceValidationError with translation_key "invalid_code" and the
// message "Invalid alarm code provided"), or text containing "code" together
// with "invalid", "incorrect" or "wrong" ("Invalid code", "Incorrect code
// given"). "Arming requires a code but none was given" matches none of
// these: it is a plain failure. Over REST, HA may answer such an error with
// a bare 500 whose body names nothing; that stays a generic failure, which
// is why calls go over the WebSocket when it is up.
func mentionsWrongCode(text string) bool {
	t := strings.ToLower(text)
	if strings.Contains(t, "invalid_code") {
		return true
	}
	if !strings.Contains(t, "code") {
		return false
	}
	return strings.Contains(t, "invalid") || strings.Contains(t, "incorrect") || strings.Contains(t, "wrong")
}

// netKind classifies a transport error: a timeout (ours or the network's)
// or an unreachable Home Assistant.
func netKind(ctx context.Context, err error) ha.ErrorKind {
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || ctx.Err() == context.DeadlineExceeded || errors.As(err, &ne) && ne.Timeout() {
		return ha.KindTimeout
	}
	return ha.KindNetwork
}

func (c *Client) authorize(req *http.Request) {
	req.Header.Set("Authorization", "Bearer "+c.token.Reveal())
}

// fetchStates is GET /api/states for the REST fallback, read through a
// bounded streaming decoder.
func (c *Client) fetchStates(ctx context.Context) ([]ha.StateEvent, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/api/states", nil)
	if err != nil {
		return nil, err
	}
	c.authorize(req)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET /api/states: %s", netKind(ctx, err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, httpsafe.ErrorBodyLimit))
		return nil, fmt.Errorf("GET /api/states: HTTP %d", resp.StatusCode)
	}
	var raw []rawState
	if err := json.NewDecoder(httpsafe.LimitReader(resp.Body, c.t.maxMessage)).Decode(&raw); err != nil {
		return nil, fmt.Errorf("GET /api/states: unreadable answer: %w", err)
	}
	return toStates(raw), nil
}

// poll feeds the sink from GET /api/states every pollInterval while the
// socket is not up, until ctx is done.
func (c *Client) poll(ctx context.Context, sink Sink) {
	tick := time.NewTicker(c.t.pollInterval)
	defer tick.Stop()
	failing := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		c.deliverMu.Lock()
		up, gen := c.up, c.gen
		c.deliverMu.Unlock()
		if up {
			continue
		}
		states, err := c.fetchStates(ctx)
		if err != nil {
			if !failing && ctx.Err() == nil {
				c.log.Warn("home assistant REST fallback failed", "path", "/api/states", "error", err.Error())
			}
			failing = true
			continue
		}
		if failing {
			c.log.Info("home assistant REST fallback is answering", "path", "/api/states")
		}
		failing = false
		c.noteMessage()
		c.deliverMu.Lock()
		if !c.up && c.gen == gen {
			if err := sink.SetStates(states); err != nil {
				c.log.Warn("home assistant: applying states", "error", err.Error())
			}
		}
		c.deliverMu.Unlock()
	}
}

func validName(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_') {
			return false
		}
	}
	return true
}
