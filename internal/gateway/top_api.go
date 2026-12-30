package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"conduit/internal/middleware"
	"conduit/internal/top"
)

// GET /api/top, POST /api/top/stop and POST /api/top/job (owner tokens;
// docs/top.md), and the same operations on the control socket.

// Control socket operations of `conduit top`. They add nothing the
// gateway's own user could not do: what they read is in that user's files
// and /proc, and the same user may signal the gateway itself.
const (
	ControlOpTopSnapshot = "top.snapshot"
	ControlOpTopStop     = "top.stop"
	ControlOpTopJob      = "top.job"
)

// TopStopRequest names the turn to stop: a session and the turn that ran in
// it when the snapshot was taken.
type TopStopRequest struct {
	Session string `json:"session"`
	Turn    string `json:"turn"`
}

// TopStopResult says what stopped.
type TopStopResult struct {
	Stopped   bool `json:"stopped"`
	Dropped   int  `json:"dropped_queued"`
	SubAgents int  `json:"sub_agents"`
}

type topRefusal struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

// StopTopTurn stops the named turn, and nothing when it is not running any
// more. by says who asked, for the log and the turn's own notice.
func (g *Gateway) StopTopTurn(req TopStopRequest, by string) (TopStopResult, error) {
	res, err := g.turns().StopTurn(req.Session, req.Turn, "conduit top")
	if err != nil {
		return TopStopResult{}, err
	}
	g.logger.Info("turn stopped from conduit top", "component", "top", "session_key", req.Session,
		"turn_id", req.Turn, "by", by, "dropped_queued", res.DroppedQueued, "sub_agents", res.SubAgents)
	return TopStopResult{Stopped: res.StoppedRunning, Dropped: res.DroppedQueued, SubAgents: res.SubAgents}, nil
}

// answerTopStop gives the HTTP status and body of a stop.
func (g *Gateway) answerTopStop(req TopStopRequest, by string) (int, any) {
	if req.Session == "" || req.Turn == "" {
		return http.StatusBadRequest, topRefusal{"name the session and the turn", "invalid_request"}
	}
	res, err := g.StopTopTurn(req, by)
	if errors.Is(err, errTurnGone) {
		return http.StatusConflict, topRefusal{err.Error(), "turn_gone"}
	}
	if err != nil {
		return http.StatusInternalServerError, topRefusal{err.Error(), "failed"}
	}
	return http.StatusOK, res
}

func (g *Gateway) handleTop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, g.TopSnapshot())
}

func (g *Gateway) handleTopStop(w http.ResponseWriter, r *http.Request) {
	var req TopStopRequest
	if by, ok := readTopPost(w, r, &req); ok {
		status, body := g.answerTopStop(req, by)
		writeJSON(w, status, body)
	}
}

func (g *Gateway) handleTopJob(w http.ResponseWriter, r *http.Request) {
	var req top.JobRequest
	if by, ok := readTopPost(w, r, &req); ok {
		w.Header().Set("Cache-Control", "no-store")
		status, body := g.answerTopJob(req, by)
		writeJSON(w, status, body)
	}
}

// readTopPost reads the body of a POST and says who sent it; false = it has
// been refused.
func readTopPost(w http.ResponseWriter, r *http.Request, req any) (by string, ok bool) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return "", false
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, controlMaxRequest)).Decode(req); err != nil {
		writeJSON(w, http.StatusBadRequest, topRefusal{"the body is not JSON", "invalid_request"})
		return "", false
	}
	by = "token"
	if info := middleware.GetAuthInfo(r.Context()); info != nil {
		by += " " + info.ClientName
	}
	return by, true
}

// topSource gives the gateway's own terminal the monitor (topui.Source).
type topSource struct {
	g    *Gateway
	user string
}

func (s topSource) Snapshot(context.Context) (top.Snapshot, error) { return s.g.TopSnapshot(), nil }

func (s topSource) Stop(_ context.Context, session, turn string) (int, error) {
	r, err := s.g.StopTopTurn(TopStopRequest{Session: session, Turn: turn}, "ssh "+s.user)
	return r.SubAgents, err
}

func (s topSource) Job(_ context.Context, req top.JobRequest) (top.Job, error) {
	return s.g.TopJob(req, "ssh "+s.user)
}
