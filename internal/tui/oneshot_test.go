package tui

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// fakeGateway is one WebSocket endpoint that records the frames a client
// sends and answers each with the canned frames registered for its type. It
// stays connected until closed, like the real gateway.
type fakeGateway struct {
	url     string
	replies map[string][]string
	// hangUpAfter lists the types whose reply ends the connection, as a
	// gateway that drops a client would.
	hangUpAfter map[string]bool
	seen        chan []byte
}

func newFakeGateway(t *testing.T, replies map[string][]string) *fakeGateway {
	t.Helper()
	f := &fakeGateway{replies: replies, seen: make(chan []byte, 16)}
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		// The gateway authenticates the upgrade by subprotocol: conduit-auth,
		// then the token. A dial that omits it never gets a connection.
		if p := websocket.Subprotocols(r); len(p) != 2 || p[0] != "conduit-auth" || p[1] == "" {
			http.Error(w, "missing conduit-auth subprotocol", http.StatusUnauthorized)
			return
		}
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var head struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(data, &head) != nil {
				continue
			}
			select {
			case f.seen <- data:
			default:
			}
			for _, reply := range f.replies[head.Type] {
				if conn.WriteMessage(websocket.TextMessage, []byte(reply)) != nil {
					return
				}
			}
			if f.hangUpAfter[head.Type] {
				return
			}
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	f.url = "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	return f
}

// sentFrame checks that what the fake recorded is a JSON object.
func sentFrame(t *testing.T, raw []byte) []byte {
	t.Helper()
	var m map[string]interface{}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("sent frame is not a JSON object: %v: %s", err, raw)
	}
	return raw
}

func dial(t *testing.T, gw *fakeGateway, token string) *OneShot {
	t.Helper()
	conn, err := DialGateway(context.Background(), gw.url, token)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// A call skips the frames that are not its reply and returns the one that
// is, with its fields intact: a command prints what the reply says.
func TestOneShotReturnsTheRepliedFrame(t *testing.T) {
	// A hello is answered with a greeting and a home snapshot; a put with the
	// op the hub delivered and then the receipt.
	gw := newFakeGateway(t, map[string][]string{
		"client_hello": {`{"type":"gateway_info","assistant_name":"Jules"}`, `{"type":"surface_op","scope":"home","op":"snapshot","rev":0}`},
		"surface_widget": {
			`{"type":"surface_op","scope":"home","op":"widget.put","rev":4,"widget":{"id":"pods"}}`,
			`{"type":"surface_result","id":"cli_7","rev":4,"delivered":2,"warnings":["could not be saved"]}`,
		},
	})
	conn := dial(t, gw, "s3cret-token")

	snapshot, err := conn.Call(map[string]interface{}{
		"type": "client_hello", "client": "conduit-widget", "capabilities": []string{"surface.v1", "surface.home.v1"},
	}, "surface_op")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot["op"] != "snapshot" || snapshot["scope"] != "home" {
		t.Fatalf("hello reply = %v, want the home snapshot", snapshot)
	}
	if sent := sentFrame(t, <-gw.seen); !strings.Contains(string(sent), `"surface.home.v1"`) || !strings.Contains(string(sent), `"conduit-widget"`) || !strings.Contains(string(sent), `"id":"cli_`) {
		t.Fatalf("hello = %s", sent)
	}

	receipt, err := conn.Call(map[string]interface{}{"type": "surface_widget", "scope": "home", "op": "widget.put"}, "surface_result")
	if err != nil {
		t.Fatal(err)
	}
	if receipt["rev"] != float64(4) || receipt["delivered"] != float64(2) {
		t.Fatalf("receipt = %v", receipt)
	}
	if w, _ := receipt["warnings"].([]interface{}); len(w) != 1 || w[0] != "could not be saved" {
		t.Fatalf("receipt warnings = %v; a script must be able to see them", receipt["warnings"])
	}
	// The frame had no id; one was added, so the gateway can answer by it.
	if sent := sentFrame(t, <-gw.seen); !strings.Contains(string(sent), `"type":"surface_widget"`) || !strings.Contains(string(sent), `"scope":"home"`) || !strings.Contains(string(sent), `"id":"cli_`) {
		t.Fatalf("widget frame = %s", sent)
	}
}

// The gateway answers a refused widget with an error_response. The call must
// surface it, naming the code, instead of waiting for a reply that never
// comes.
func TestOneShotReportsTheGatewaysError(t *testing.T) {
	gw := newFakeGateway(t, map[string][]string{
		"surface_widget": {`{"type":"error_response","code":"forbidden","message":"This connection cannot change the home screen"}`},
	})
	conn := dial(t, gw, "tok")
	_, err := conn.Call(map[string]interface{}{"type": "surface_widget"}, "surface_result")
	if err == nil || !strings.Contains(err.Error(), "forbidden") || !strings.Contains(err.Error(), "cannot change the home screen") {
		t.Fatalf("err = %v, want the gateway's forbidden error", err)
	}
	var ge *GatewayError
	if !errors.As(err, &ge) || ge.Code != "forbidden" {
		t.Fatalf("err = %T %v, want a *GatewayError with the code", err, err)
	}
}

// An error_response with no code is still reported, not treated as a reply.
func TestOneShotErrorWithoutCode(t *testing.T) {
	gw := newFakeGateway(t, map[string][]string{
		"surface_widget": {`{"type":"error_response","message":"something went wrong"}`},
	})
	conn := dial(t, gw, "tok")
	_, err := conn.Call(map[string]interface{}{"type": "surface_widget"}, "surface_result")
	var ge *GatewayError
	if !errors.As(err, &ge) || ge.Code != "error" || !strings.Contains(err.Error(), "something went wrong") {
		t.Fatalf("err = %v, want a GatewayError with the default code", err)
	}
}

// A command whose reply never arrives must fail, not hang.
func TestOneShotFailsWhenNothingAnswers(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replies map[string][]string
	}{
		// The gateway accepts the frame but never sends a matching reply.
		{"no reply", map[string][]string{"surface_widget": {}}},
		// It sends something else and then nothing.
		{"unrelated frame", map[string][]string{"surface_widget": {`{"type":"session_info","model":"m"}`}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := dial(t, newFakeGateway(t, tc.replies), "tok")
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			started := time.Now()
			_, err := conn.CallContext(ctx, map[string]interface{}{"type": "surface_widget"}, "surface_result")
			if err == nil {
				t.Fatal("a call with no reply must fail, not hang")
			}
			if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "surface_result") {
				t.Fatalf("err = %v, want a deadline error naming the expected frame", err)
			}
			if time.Since(started) > 2*time.Second {
				t.Fatalf("the call took %s, the deadline was not honoured", time.Since(started))
			}
		})
	}
}

// When the peer hangs up without answering, the call ends with an error.
func TestOneShotFailsWhenTheGatewayHangsUp(t *testing.T) {
	gw := newFakeGateway(t, map[string][]string{"surface_widget": {}})
	// The gateway reads the request and drops the connection without a word.
	gw.hangUpAfter = map[string]bool{"surface_widget": true}
	conn := dial(t, gw, "tok")
	_, err := conn.Call(map[string]interface{}{"type": "surface_widget"}, "surface_result")
	if err == nil {
		t.Fatal("a call cut off by a closed connection must fail")
	}
	if !strings.Contains(err.Error(), "closed the connection") {
		t.Fatalf("err = %v, want a closed-connection error", err)
	}
}

func TestOneShotRefusesToDialWithoutAToken(t *testing.T) {
	gw := newFakeGateway(t, nil)
	if _, err := DialGateway(context.Background(), gw.url, ""); err == nil || !strings.Contains(err.Error(), "token") {
		t.Fatalf("err = %v, want a missing-token error", err)
	}
}

func TestOneShotReportsADialFailure(t *testing.T) {
	if _, err := DialGateway(context.Background(), "ws://127.0.0.1:1/ws", "tok"); err == nil || !strings.Contains(err.Error(), "connect") {
		t.Fatalf("err = %v, want a connection error", err)
	}
}

// Closing twice is harmless, and a call after Close fails rather than
// blocking for ever.
func TestOneShotCloseIsIdempotent(t *testing.T) {
	conn := dial(t, newFakeGateway(t, nil), "tok")
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := conn.CallContext(ctx, map[string]interface{}{"type": "surface_widget"}, "surface_result"); err == nil {
		t.Fatal("a call after Close must fail")
	}
}
