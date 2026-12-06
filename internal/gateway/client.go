package gateway

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"go.uber.org/zap"

	"github.com/sergezossimov0/meters/internal/domain"
	"github.com/sergezossimov0/meters/internal/retry"
	"github.com/sergezossimov0/meters/internal/sign"
)

// Errors of Client.SendBatch; check them with errors.Is.
var (
	// ErrPoison: the server refused the batch itself (400, 413). Sending it
	// again would fail again, so its readings are dropped (spec п. 7.4).
	ErrPoison = errors.New("server refused the batch")
	// ErrAuth: the server refused the gateway (401, 403). The readings stay:
	// the key may be fixed or the gateway unblocked.
	ErrAuth = errors.New("server refused the gateway")
	// errTransient marks failures worth repeating: no connection, a timeout,
	// 5xx, an unsigned or wrongly signed answer.
	errTransient = errors.New("transient failure")
)

// Client limits.
const (
	// RequestTimeout bounds one attempt, connection to last byte.
	RequestTimeout = 30 * time.Second
	// maxAnswerBytes bounds the uncompressed answer.
	maxAnswerBytes = 1 << 20

	gatewayKeyHeader = "X-Gateway-Key"
)

// Client talks to the server's gateway API: gzip both ways, HashSHA256 on the
// uncompressed bodies, repeats after 1, 3 and 5 s (spec п. 6.1, 7.4). At most
// MaxConcurrent requests are on the wire at once, batches and heartbeats
// together (spec п. 7.2, -l).
type Client struct {
	baseURL    string
	gatewayKey string
	signKey    []byte
	http       *http.Client
	retry      retry.Retrier
	slots      chan struct{} // a token per request on the wire
}

// ClientOptions configure a Client.
type ClientOptions struct {
	BaseURL       string
	GatewayKey    string
	SignKey       []byte            // empty: no signing
	MaxConcurrent int               // -l; below 1 is 1
	Transport     http.RoundTripper // nil: http.DefaultTransport
	Stats         *Stats            // counts the repeats; nil: not counted
	Log           *zap.Logger
}

// NewClient returns a client of the server at o.BaseURL.
func NewClient(o ClientOptions) *Client {
	stats := o.Stats
	if stats == nil {
		stats = &Stats{}
	}
	return &Client{
		baseURL:    o.BaseURL,
		gatewayKey: o.GatewayKey,
		signKey:    o.SignKey,
		http: &http.Client{
			Timeout:   RequestTimeout,
			Transport: o.Transport,
			// Never follow a redirect: Go would send X-Gateway-Key (and, on
			// 307/308, the batch) to the new address, maybe another host.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		slots: make(chan struct{}, max(o.MaxConcurrent, 1)),
		retry: retry.Retrier{
			Retryable: func(err error) bool { return errors.Is(err, errTransient) },
			OnRetry: func(attempt int, wait time.Duration, err error) {
				stats.sendRetries.Add(1)
				o.Log.Warn("send failed, retrying",
					zap.Int("attempt", attempt), zap.Duration("wait", wait), zap.Error(err))
			},
		},
	}
}

// SendBatch posts a batch of readings and returns the server's answer. An
// answer that does not account for every reading sent is an error: the
// readings stay in the buffer (a resend is safe, the server counts what it
// already has as duplicates).
func (c *Client) SendBatch(ctx context.Context, req domain.BatchRequest) (domain.BatchResult, error) {
	var res domain.BatchResult
	if err := c.post(ctx, "/gateway/v1/readings", req, &res); err != nil {
		return domain.BatchResult{}, err
	}
	if err := checkResult(req, res); err != nil {
		return domain.BatchResult{}, fmt.Errorf("unexpected answer: %w", err)
	}
	return res, nil
}

// checkResult checks that every reading of req is in exactly one part of
// res (spec п. 6.1): accepted, duplicates or a rejection with its index.
// A rejected device_status (domain.StatusIndex) is not a reading.
//
// A rejection names a reading by device and its index within its item, and
// a device may fill several items, so (device, index) is unique only up to
// the number of the device's items that have that index: each rejection
// takes one such slot, and one more than there are slots means the answer
// counted a reading twice. The same holds for device_status rejections and
// the device's items that carry a status.
func checkResult(req domain.BatchRequest, res domain.BatchResult) error {
	if res.Rejected == nil {
		return errors.New(`no "rejected" list`)
	}
	type slots struct {
		readings []int // index -> items of the device with that reading, then rejections left
		status   int   // items of the device with device_status, then rejections left
	}
	free := make(map[string]*slots, len(req.Items))
	total := 0
	for _, it := range req.Items {
		s := free[it.DeviceSerial]
		if s == nil {
			s = &slots{}
			free[it.DeviceSerial] = s
		}
		for j := range it.Readings {
			if j == len(s.readings) {
				s.readings = append(s.readings, 0)
			}
			s.readings[j]++
		}
		if it.DeviceStatus != nil {
			s.status++
		}
		total += len(it.Readings)
	}
	rejected := 0
	for _, r := range res.Rejected {
		s, ok := free[r.DeviceSerial]
		switch {
		case !ok:
			return fmt.Errorf("rejection of device %q not in the batch", r.DeviceSerial)
		case r.Index == domain.StatusIndex:
			if s.status == 0 {
				return fmt.Errorf("rejection of %q device_status: not sent or already rejected", r.DeviceSerial)
			}
			s.status--
		case r.Index < 0 || r.Index >= len(s.readings):
			return fmt.Errorf("rejection of %q reading %d: out of range", r.DeviceSerial, r.Index)
		case s.readings[r.Index] == 0:
			return fmt.Errorf("rejection of %q reading %d: already rejected", r.DeviceSerial, r.Index)
		default:
			s.readings[r.Index]--
			rejected++
		}
	}
	if res.Accepted < 0 || res.Duplicates < 0 || res.Accepted+res.Duplicates+rejected != total {
		return fmt.Errorf("%d accepted + %d duplicates + %d rejected readings, %d sent",
			res.Accepted, res.Duplicates, rejected, total)
	}
	return nil
}

// SendHeartbeat posts a snapshot; applied is false when the server already
// has it or a newer one, which is success too (spec п. 6.1).
func (c *Client) SendHeartbeat(ctx context.Context, hb domain.Heartbeat) (applied bool, err error) {
	var res struct {
		Applied bool `json:"applied"`
	}
	err = c.post(ctx, "/gateway/v1/heartbeat", hb, &res)
	return res.Applied, err
}

// post sends in as JSON to path and decodes a 200 answer into out.
func (c *Client) post(ctx context.Context, path string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return fmt.Errorf("encode request: %w", err)
	}
	var sig string
	if len(c.signKey) > 0 {
		sig = sign.Sum(body, c.signKey) // over the uncompressed body
	}
	var zbuf bytes.Buffer
	zw := gzip.NewWriter(&zbuf)
	_, _ = zw.Write(body) // writes into memory cannot fail
	_ = zw.Close()

	return c.retry.Do(ctx, func(ctx context.Context) error {
		answer, err := c.attempt(ctx, path, zbuf.Bytes(), sig)
		if err != nil {
			return err
		}
		if out != nil {
			if err := json.Unmarshal(answer, out); err != nil {
				return fmt.Errorf("decode answer: %w", err)
			}
		}
		return nil
	})
}

// attempt makes one request and returns the uncompressed body of a 200. It
// holds a slot only for the request itself: a pause between repeats leaves
// it to others.
func (c *Client) attempt(ctx context.Context, path string, gzBody []byte, sig string) ([]byte, error) {
	select {
	case c.slots <- struct{}{}:
		defer func() { <-c.slots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(gzBody))
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	// Set by hand, so the transport does not decompress the answer itself:
	// the signature is checked here, over the uncompressed body.
	req.Header.Set("Accept-Encoding", "gzip")
	req.Header.Set(gatewayKeyHeader, c.gatewayKey)
	if sig != "" {
		req.Header.Set(sign.Header, sig)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, err // the caller gave up: no repeats
		}
		return nil, fmt.Errorf("%w: %w", errTransient, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if code := resp.StatusCode; code >= 300 && code < 400 {
		// Checked before the signature: an unsigned redirect is not a
		// transient failure, repeating it would get the same. The readings
		// stay for the next cycle; the target goes to the log.
		return nil, fmt.Errorf("unexpected answer %d: redirect to %q is not followed", code, resp.Header.Get("Location"))
	}

	answer, err := readAnswer(resp)
	if err != nil {
		return nil, fmt.Errorf("%w: read answer: %w", errTransient, err)
	}
	if len(c.signKey) > 0 && !sign.Verify(answer, c.signKey, resp.Header.Get(sign.Header)) {
		return nil, fmt.Errorf("%w: answer %d is not signed correctly", errTransient, resp.StatusCode)
	}

	switch code := resp.StatusCode; {
	case code == http.StatusOK:
		return answer, nil
	case code == http.StatusBadRequest || code == http.StatusRequestEntityTooLarge:
		return nil, fmt.Errorf("%w: %d %s", ErrPoison, code, errorText(answer))
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return nil, fmt.Errorf("%w: %d %s", ErrAuth, code, errorText(answer))
	case code >= 500:
		return nil, fmt.Errorf("%w: %d %s", errTransient, code, errorText(answer))
	default:
		// 404, 405, 415…: a wrong address or an incompatible server. Not
		// repeated now, but the readings stay for the next cycle.
		return nil, fmt.Errorf("unexpected answer %d %s", code, errorText(answer))
	}
}

// readAnswer reads the body, uncompressing it if the server used gzip.
func readAnswer(resp *http.Response) ([]byte, error) {
	r := io.Reader(resp.Body)
	if resp.Header.Get("Content-Encoding") == "gzip" {
		zr, err := gzip.NewReader(resp.Body)
		if err != nil {
			return nil, err
		}
		defer func() { _ = zr.Close() }()
		r = zr
	}
	body, err := io.ReadAll(io.LimitReader(r, maxAnswerBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxAnswerBytes {
		return nil, fmt.Errorf("answer longer than %d bytes", maxAnswerBytes)
	}
	return body, nil
}

// errorText takes the message from {"error": "..."} for logs.
func errorText(body []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil && e.Error != "" {
		return e.Error
	}
	return ""
}
