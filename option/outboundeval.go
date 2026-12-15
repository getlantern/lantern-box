package option

import "github.com/sagernet/sing/common/json/badoption"

// OutboundEvalServiceOptions configures outbound evaluation.
type OutboundEvalServiceOptions struct {
	// StartIdle ignores Token and CountryCode until Update supplies a grant.
	StartIdle bool `json:"-"`

	// AcquireURL, AttestURL and SubmitURL must be absolute HTTPS URLs with a hostname.
	AcquireURL string `json:"acquire_url"`
	AttestURL  string `json:"attest_url"`
	SubmitURL  string `json:"submit_url"`

	// Token authenticates acquisition and submission unless StartIdle is set.
	Token string `json:"token"`

	// CountryCode is the market under evaluation, as an ISO-3166 alpha-2 code
	// in either case. It is required unless StartIdle is set.
	CountryCode string `json:"country_code,omitempty"`

	// ControlOutboundTag carries every control API call. Exit attestation is
	// attributed to the address it arrives from, so this outbound must egress
	// on the physical interface.
	// Default "direct", which the configuration has to declare: sing-box
	// creates an implicit direct outbound only for a configuration that
	// declares no outbounds at all.
	ControlOutboundTag string `json:"control_outbound_tag,omitempty"`

	// PollInterval is the wait before the first assignment request.
	// Default 5m.
	PollInterval badoption.Duration `json:"poll_interval,omitempty"`

	// NoAssignmentInterval spaces the next assignment request from one the
	// server had nothing for, or whose cycle failed with an error that is not
	// retried with backoff.
	// A cycle that outlasts it is followed by the next request at once.
	// Default 5m.
	NoAssignmentInterval badoption.Duration `json:"no_assignment_interval,omitempty"`

	// MinFreshSessionDelay is the least wait before each window, applied when
	// an assignment asks for less, so consecutive windows sample different
	// network moments. Default 30s.
	MinFreshSessionDelay badoption.Duration `json:"min_fresh_session_delay,omitempty"`

	// MaxRetryBackoff caps the backoff applied to retryable control
	// API failures. Default 10m.
	MaxRetryBackoff badoption.Duration `json:"max_retry_backoff,omitempty"`

	// StatePath is the absolute path of a file where the service keeps its
	// progress with the token's assignment, including the measured report's
	// credentials, and a digest of the token once the assignment is reported,
	// refused or expired. A service started again resumes the same assignment
	// within the data it has left, or requests nothing for a recorded token;
	// the server would otherwise hand the token new work. A file the service
	// cannot read or write stops it before it spends more of the user's data.
	// On Windows the file takes its directory's access, so that directory must
	// be private to the service's user. Only the most recent tokens are kept.
	// Empty keeps progress only for the service lifetime.
	StatePath string `json:"state_path,omitempty"`

	// NTPServer is queried for the time an assignment's expiry and observations
	// are judged against. Ignored when the box already runs a time service.
	// Default pool.ntp.org:123.
	NTPServer string `json:"ntp_server,omitempty"`

	// RequestTimeout bounds each individual HTTP request the service makes.
	// Default 15s.
	RequestTimeout badoption.Duration `json:"request_timeout,omitempty"`

	// MaxResponseBytes caps how much of a measurement response is read.
	// Throughput is reported over the bytes actually read. Default 1 MiB.
	MaxResponseBytes int64 `json:"max_response_bytes,omitempty"`

	// MaxAssignmentBytes caps the response bodies one assignment may read at
	// worst, over every window, both targets and every time the service
	// measures the assignment again, across restarts when StatePath is set;
	// protocol overhead and transport read-ahead are outside it, so it bounds
	// rather than accounts for network use. The candidate target is proxied,
	// so this is the user's data the service spends, and an assignment whose
	// grid could exceed it is refused rather than measured. Default 32 MiB.
	MaxAssignmentBytes int64 `json:"max_assignment_bytes,omitempty"`

	// MaxWindows and MaxAttemptsPerWindow bound the sample an assignment may ask
	// for. An assignment exceeding either is refused without being measured.
	// Defaults 8 and 8.
	MaxWindows           uint32 `json:"max_windows,omitempty"`
	MaxAttemptsPerWindow uint32 `json:"max_attempts_per_window,omitempty"`
}
