package scheduler

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// The causes a failure is sorted under. They come from the error's text, so
// they are a guess where it is; CauseOther is what no rule knows.
const (
	CauseTimeout     = "timeout"
	CauseInterrupted = "interrupted"
	CauseModel       = "model"
	CauseSignIn      = "sign-in"
	CauseLimit       = "limit"
	CauseNetwork     = "network"
	CauseTooLong     = "too long"
	CauseDelivery    = "delivery"
	CauseSchedule    = "schedule"
	CauseExit        = "exit"
	CauseMissed      = "missed"
	CauseOther       = "error"
)

// ErrNotDelivered is what an executor wraps when the job did its work and
// its reply did not reach the chat.
var ErrNotDelivered = errors.New("the reply was not delivered")

var (
	errMissed   = errors.New("the job was due and its command did not start")
	errSchedule = errors.New("the job is not scheduled")
)

// ScriptError is a command of the crontab that ended with a status other
// than 0.
type ScriptError struct {
	Status int
	Stderr string // the end of it
}

func (e *ScriptError) Error() string {
	t := fmt.Sprintf("exit status %d", e.Status)
	if s := strings.TrimSpace(e.Stderr); s != "" {
		t += ": " + s
	}
	return t
}

var causeRules = []struct {
	cause string
	re    *regexp.Regexp
}{
	{CauseSignIn, regexp.MustCompile(`(?i)\b40[13]\b|unauthori[sz]ed|authenticat|invalid.{0,10}(api.?key|token)|permission_error|oauth|credential`)},
	{CauseLimit, regexp.MustCompile(`(?i)\b(429|529)\b|rate.?limit|overloaded|quota|insufficient.{0,10}(credit|balance)|too many requests|budget`)},
	{CauseTooLong, regexp.MustCompile(`(?i)prompt is too long|context.{0,12}(length|window|size)|maximum context|too many tokens`)},
	{CauseModel, regexp.MustCompile(`(?i)no provider|unknown model|model.{0,60}(not found|not available|does not exist|unknown)|not_found_error|provider.{0,40}(not found|not configured|disabled|unknown)`)},
	{CauseNetwork, regexp.MustCompile(`(?i)connection (refused|reset)|no such host|dial tcp|unexpected EOF|\bEOF\b|broken pipe|no route to host|tls:|network is unreachable|\b50[0234]\b|i/o timeout`)},
}

// causeOf sorts a run's error.
func causeOf(err error) string {
	var script *ScriptError
	switch {
	case errors.As(err, &script):
		return CauseExit
	case errors.Is(err, errMissed):
		return CauseMissed
	case errors.Is(err, errSchedule):
		return CauseSchedule
	case errors.Is(err, ErrNotDelivered):
		return CauseDelivery
	case isTimeout(err):
		return CauseTimeout
	}
	text := err.Error()
	for _, r := range causeRules {
		if r.re.MatchString(text) {
			return r.cause
		}
	}
	return CauseOther
}

// CauseHint says what a cause usually takes to repair.
func (f Failure) CauseHint() string {
	switch f.Cause {
	case CauseTimeout:
		return "The run took longer than it may, mostly because the model or a tool was slow. Look whether the model's server is loaded or stuck, give the job a faster model, or ask for less in one run."
	case CauseInterrupted:
		return "The gateway stopped while the job ran. The job itself is not at fault: retry it, or wait for its next run."
	case CauseModel:
		return "The job's model is not one a provider has. Choose another in the job, or repair the provider or alias under AI."
	case CauseSignIn:
		return "The provider or service refused the credentials. Renew the key or sign in again (conduit auth login), then retry."
	case CauseLimit:
		return "A provider's limit or a budget was reached. Retry later, move the job to a quieter hour, or give it another model."
	case CauseNetwork:
		return "A server could not be reached or broke off. Look whether it runs (Models, Services), then retry."
	case CauseTooLong:
		return "The request was longer than the model reads. Shorten the prompt or give the job a model with more room."
	case CauseDelivery:
		return "The work was done, but its reply did not get to the chat. Look at the channel under Services. A retry does the work again."
	case CauseSchedule:
		return "The schedule cannot be read, so the job never runs. Set a new one."
	case CauseMissed:
		return "Is the cron daemon running (systemctl status cron)? A command the shell cannot read, such as one with an open quote, also never starts."
	case CauseExit:
		switch status, _, _ := strings.Cut(strings.TrimPrefix(f.Error, "exit status "), ":"); status {
		case "127":
			return "The shell did not find a command. Cron's PATH is short: give full paths."
		case "126":
			return "A file is there but may not be run: look at its permissions."
		case "137":
			return "A process was killed, often because memory ran out."
		}
		return "The command ended with an error; run it by hand to see all it prints. If this status is normal for it, end it with || true."
	}
	return ""
}
