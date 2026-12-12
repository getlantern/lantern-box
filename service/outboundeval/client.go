package outboundeval

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	A "github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing/common/json"
	M "github.com/sagernet/sing/common/metadata"

	"github.com/getlantern/lantern-box/option"
)

// successStatus reports whether a status code is a 2xx.
func successStatus(code int) bool {
	return code >= http.StatusOK && code < http.StatusMultipleChoices
}

// ErrNoAssignment means the server has nothing for this runner to measure at
// the moment. It is the steady state of a fleet with no evaluation running, not
// a fault, and it is resolved by asking again later.
var ErrNoAssignment = errors.New("no outbound evaluation assignment available")

// errMalformedResponse means a 2xx response body exceeded
// maxControlResponseBytes or did not decode.
var errMalformedResponse = errors.New("malformed control API response")

// maxControlResponseBytes bounds a control API response, which carries an
// assignment or an attestation and nothing large.
const maxControlResponseBytes int64 = 1 << 20

// apiError is a control API response outside 2xx.
type apiError struct {
	status int
}

func (e apiError) Error() string {
	return fmt.Sprintf("control API returned HTTP status %d", e.status)
}

// retryable reports whether the same request may succeed unchanged later: a
// 408, 429 or 5xx. Any other refusal needs a different request.
func (e apiError) retryable() bool {
	return e.status == http.StatusRequestTimeout || e.status == http.StatusTooManyRequests ||
		e.status >= http.StatusInternalServerError
}

// final reports whether the server has refused a bearer-authenticated request
// for good: 401 for a runner token it does not accept, 403 when the assignment
// the request names has ended or its report token is no longer accepted, 409
// when the request's idempotency key is already bound to other content.
func (e apiError) final() bool {
	return e.status == http.StatusUnauthorized || e.status == http.StatusForbidden ||
		e.status == http.StatusConflict
}

// apiClient talks to the control API over one outbound. Every call travels that
// outbound, including attestation, whose source address the server attributes
// the measurement to.
type apiClient struct {
	ctx            context.Context
	http           *http.Client
	acquireURL     string
	attestURL      string
	submitURL      string
	requestTimeout time.Duration
}

func newAPIClient(
	ctx context.Context,
	out A.Outbound,
	now func() time.Time,
	options option.OutboundEvalServiceOptions,
) *apiClient {
	return &apiClient{
		ctx: ctx,
		http: &http.Client{
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
					return out.DialContext(ctx, network, M.ParseSocksaddr(address))
				},
				TLSClientConfig: &tls.Config{
					Time:    now,
					RootCAs: A.RootPoolFromContext(ctx),
				},
				// Cycles are minutes apart, so a connection idle for longer is
				// not worth parking through the control outbound.
				IdleConnTimeout: 90 * time.Second,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		acquireURL:     options.AcquireURL,
		attestURL:      options.AttestURL,
		submitURL:      options.SubmitURL,
		requestTimeout: time.Duration(options.RequestTimeout),
	}
}

func (c *apiClient) close() {
	c.http.CloseIdleConnections()
}

// acquire asks for one assignment, returning ErrNoAssignment when the server
// has nothing to measure.
func (c *apiClient) acquire(token string, request AssignmentRequest) (Assignment, error) {
	var assignment Assignment
	err := c.post(c.ctx, c.acquireURL, token, request, &assignment)
	var status apiError
	if errors.As(err, &status) && status.status == http.StatusServiceUnavailable {
		return Assignment{}, ErrNoAssignment
	}
	if errors.Is(err, errMalformedResponse) {
		return Assignment{}, fmt.Errorf("%w: acquire assignment: %w", ErrInvalidContract, err)
	}
	if err != nil {
		return Assignment{}, fmt.Errorf("acquire assignment: %w", err)
	}
	return assignment, nil
}

// attest exchanges one window's challenge for an attestation token. It carries
// no bearer credential: the challenge is the authorization.
func (c *apiClient) attest(ctx context.Context, request AttestationRequest) (Attestation, error) {
	// Attestation names the address a request arrives from, and a pooled
	// connection may still leave through an interface the device has moved off.
	c.http.CloseIdleConnections()
	var attestation Attestation
	if err := c.post(ctx, c.attestURL, "", request, &attestation); err != nil {
		return Attestation{}, fmt.Errorf("attest window: %w", err)
	}
	return attestation, nil
}

func (c *apiClient) submit(token string, report Report) error {
	if err := c.post(c.ctx, c.submitURL, token, report, nil); err != nil {
		return fmt.Errorf("submit report: %w", err)
	}
	return nil
}

func (c *apiClient) post(ctx context.Context, endpoint, token string, request, response any) error {
	body, err := json.Marshal(request)
	if err != nil {
		return fmt.Errorf("encode request: %w", err)
	}
	requestCtx, cancel := context.WithTimeout(ctx, c.requestTimeout)
	defer cancel()
	httpRequest, err := http.NewRequestWithContext(requestCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	if token != "" {
		httpRequest.Header.Set("Authorization", "Bearer "+token)
	}
	httpResponse, err := c.http.Do(httpRequest)
	if err != nil {
		return fmt.Errorf("post: %w", err)
	}
	defer httpResponse.Body.Close()
	if !successStatus(httpResponse.StatusCode) {
		// Draining leaves the connection reusable for the retry.
		_, _ = io.Copy(io.Discard, io.LimitReader(httpResponse.Body, maxControlResponseBytes))
		return apiError{status: httpResponse.StatusCode}
	}
	if response == nil {
		// The 2xx already accepted the request; a failed drain costs only the
		// connection.
		_, _ = io.Copy(io.Discard, io.LimitReader(httpResponse.Body, maxControlResponseBytes))
		return nil
	}
	// Reading the body first tells a response cut short in transit from one
	// that does not decode, including one longer than the limit.
	data, err := io.ReadAll(io.LimitReader(httpResponse.Body, maxControlResponseBytes+1))
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}
	if int64(len(data)) > maxControlResponseBytes {
		return fmt.Errorf("%w: longer than %d bytes", errMalformedResponse, maxControlResponseBytes)
	}
	if err := json.UnmarshalContext(c.ctx, data, response); err != nil {
		return fmt.Errorf("%w: %w", errMalformedResponse, err)
	}
	return nil
}
