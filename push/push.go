// Package push sends iOS push notifications (APNs) for order events
// (MO-030, contracts/push-notifications.yaml).
//
// The pieces:
//
//   - Store (store.go): the push_devices table — who to notify.
//   - Sender (this file): delivers one Notification to one device token.
//     APNsSender (apns.go) talks to Apple; LogSender (log_sender.go) only
//     logs, and is what runs when no APNs credentials are configured.
//   - Dispatcher (dispatcher.go): turns an order event into the right
//     pushes for the right recipients, and sends them on a background
//     goroutine so a slow APNs never delays an HTTP request.
//   - Formatting helpers (format.go): money, times, "#A1B2", reason text.
//
// The handlers package owns the order types, so it adapts its order events
// into this package's Order / Event structs (handlers/push_devices.go). That
// keeps push free of any dependency on handlers.
package push

import (
	"context"
	"errors"
	"fmt"
)

// Device roles (push_devices.role).
const (
	RoleCustomer = "customer"
	RoleStaff    = "staff"
)

// APNs environments (push_devices.environment). A token only works on the
// gateway it was issued for.
const (
	EnvSandbox    = "sandbox"
	EnvProduction = "production"
)

// PlatformIOS is the only platform supported today.
const PlatformIOS = "ios"

// Notification is one push to one device.
type Notification struct {
	// Token is the APNs device token (lowercase hex).
	Token string
	// Environment says which gateway the token belongs to.
	Environment string
	// Priority is the apns-priority header: 10 = deliver now (alerts),
	// 5 = deliver when convenient (the quiet auto-accept notice).
	Priority int
	// CollapseID is the apns-collapse-id header (<orderId>-<type>), so a
	// retried push replaces the earlier one instead of stacking.
	CollapseID string
	// Payload is the JSON body sent to APNs (aps + custom keys).
	Payload Payload
}

// Payload is the APNs JSON body (PushPayload in the contract). The custom
// keys sit at the top level next to `aps`.
type Payload struct {
	APS        APS    `json:"aps"`
	Type       string `json:"type"`
	OrderID    string `json:"orderId"`
	LocationID string `json:"locationId"`
	Status     string `json:"status"`
	// Reason is only set on order_declined / order_cancelled.
	Reason string `json:"reason,omitempty"`
}

// APS is the Apple-defined part of the payload.
type APS struct {
	Alert Alert `json:"alert"`
	// Sound is "default", or empty (omitted) for the silent auto-accept banner.
	Sound             string `json:"sound,omitempty"`
	InterruptionLevel string `json:"interruption-level,omitempty"`
	ThreadID          string `json:"thread-id,omitempty"`
}

// Alert is the visible title + body.
type Alert struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

// Sender delivers a notification. Implementations must be safe for use
// from one goroutine at a time (the Dispatcher only uses one worker), and
// should be safe for concurrent use in general.
type Sender interface {
	Send(ctx context.Context, n Notification) error
}

// SendError is a delivery failure reported by APNs.
type SendError struct {
	// StatusCode is the HTTP status from APNs (0 for transport errors).
	StatusCode int
	// Reason is APNs' `reason` string, e.g. "BadDeviceToken".
	Reason string
	// DeadToken is true when the token will never work again and its
	// registration should be deleted (410 / Unregistered, or BadDeviceToken
	// from the token's own gateway).
	DeadToken bool
}

func (e *SendError) Error() string {
	return fmt.Sprintf("apns: status %d reason %q", e.StatusCode, e.Reason)
}

// IsDeadToken reports whether err means the device token should be removed.
func IsDeadToken(err error) bool {
	var se *SendError
	return errors.As(err, &se) && se.DeadToken
}
