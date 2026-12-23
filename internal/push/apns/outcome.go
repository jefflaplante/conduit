package apns

import "net/http"

// Outcome is what the sender does with an APNs answer.
type Outcome int

const (
	// Accepted: APNs took it (not proof of delivery).
	Accepted Outcome = iota
	// DropDevice: the token is dead or belongs elsewhere; forget it and
	// never retry (Apple forbids retrying these).
	DropDevice
	// ProviderFault: the key, key id or team id is wrong or revoked; every
	// send in the environment will fail the same way.
	ProviderFault
	// Retry: Apple or the network failed; one bounded retry may help.
	Retry
	// DeviceBusy: too many requests to one token; back that device off.
	DeviceBusy
	// Bug: a request Conduit built wrong; log it, never retry.
	Bug
)

func (o Outcome) String() string {
	switch o {
	case Accepted:
		return "accepted"
	case DropDevice:
		return "drop_device"
	case ProviderFault:
		return "provider_fault"
	case Retry:
		return "retry"
	case DeviceBusy:
		return "device_busy"
	}
	return "bug"
}

// Classify maps a response to an Outcome (Apple's "Handling notification
// responses from APNs" table).
func Classify(r Response) Outcome {
	switch r.Status {
	case http.StatusOK:
		return Accepted
	case http.StatusGone:
		return DropDevice // Unregistered, ExpiredToken
	case http.StatusTooManyRequests:
		if r.Reason == "TooManyProviderTokenUpdates" {
			return ProviderFault
		}
		return DeviceBusy
	case http.StatusForbidden:
		return ProviderFault
	case http.StatusBadRequest:
		switch r.Reason {
		case "BadDeviceToken", "DeviceTokenNotForTopic", "TopicDisallowed", "BadTopic":
			return DropDevice
		}
		return Bug
	case http.StatusRequestEntityTooLarge:
		return Bug
	}
	if r.Status >= 500 {
		return Retry
	}
	return Bug
}
