package embedding

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/jefflaplante/vecgo/embedder"

	"conduit/internal/httpsafe"
)

// maxRetries is how often a text to index is sent again. A query is sent
// once: a search is waiting, and can do without.
const maxRetries = 3

// newClient makes an HTTP client that gives up soon on a machine that is
// off. timeout is for the whole request, 0 = the caller's context decides.
func newClient(timeout time.Duration) *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DialContext = (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	return &http.Client{Timeout: timeout, Transport: t}
}

// post sends in as JSON and reads the answer into out, up to retries more
// times while the server is busy or away. who starts every error; one that
// says the server is not available wraps embedder.ErrUnavailable.
func post(ctx context.Context, c *http.Client, who, url, key string, in, out any, retries int) error {
	body, err := json.Marshal(in)
	if err != nil {
		return fmt.Errorf("%s: marshal request: %w", who, err)
	}
	for attempt := 0; ; attempt++ {
		answer, again, err := postOnce(ctx, c, who, url, key, body)
		if err == nil {
			if err := json.Unmarshal(answer, out); err != nil {
				return fmt.Errorf("%s: unmarshal response: %w", who, err)
			}
			return nil
		}
		if !again || attempt >= retries {
			return err
		}
		select { // 1s, 2s, 4s
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second << attempt):
		}
	}
}

func postOnce(ctx context.Context, c *http.Client, who, url, key string, body []byte) (answer []byte, again bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, false, fmt.Errorf("%s: create request: %w", who, err)
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := c.Do(req)
	if err != nil {
		if ctx.Err() == nil && !slowAnswer(err) {
			return nil, true, fmt.Errorf("%s: request failed: %w: %w", who, embedder.ErrUnavailable, err)
		}
		return nil, true, fmt.Errorf("%s: request failed: %w", who, err)
	}
	defer resp.Body.Close()
	answer, err = httpsafe.ReadLimited(resp.Body, httpsafe.APIBodyLimit) // conduit-31jg.7
	if err != nil {
		return nil, true, fmt.Errorf("%s: read response: %w", who, err)
	}
	switch code := resp.StatusCode; code {
	case http.StatusOK:
		return answer, false, nil
	case http.StatusTooManyRequests:
		return nil, true, fmt.Errorf("%s: rate limited (429): %w", who, embedder.ErrUnavailable)
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return nil, true, fmt.Errorf("%s: API error %d: %w: %s", who, code, embedder.ErrUnavailable, answer)
	default:
		return nil, code >= 500 || code < 400, fmt.Errorf("%s: API error %d: %s", who, code, answer)
	}
}

// slowAnswer: the server was reached and took too long. That can be this one
// text's fault, so it does not count as the server being away.
func slowAnswer(err error) bool {
	var ne net.Error
	var op *net.OpError
	return errors.As(err, &ne) && ne.Timeout() && !(errors.As(err, &op) && op.Op == "dial")
}
