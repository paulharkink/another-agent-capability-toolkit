package mcp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"
)

const (
	healthWaitLimit        = 5 * time.Minute
	healthStartupWaitLimit = 30 * time.Second
	healthBodyLimit        = 64 << 10
	wsaConnRefused         = syscall.Errno(10061)
)

var ErrMCPUnauthorized = errors.New("MCP returned HTTP 401")

type healthTransportError struct {
	cause string
	err   error
}

func (e healthTransportError) Error() string { return "MCP health request failed: " + e.cause }
func (e healthTransportError) Unwrap() error { return e.err }
func (e healthTransportError) Is(target error) bool {
	return target == syscall.ECONNREFUSED && errors.Is(e.err, wsaConnRefused)
}

func safeHealthTransportError(err error) error {
	return healthTransportError{cause: safeHealthTransportCause(err), err: err}
}

func safeHealthTransportCause(err error) string {
	var networkErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &networkErr) && networkErr.Timeout()) {
		return "request timed out"
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return "DNS lookup failed"
	}
	if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, wsaConnRefused) {
		return "connection refused"
	}
	if errors.Is(err, syscall.ENETUNREACH) {
		return "network unreachable"
	}
	if errors.Is(err, syscall.EHOSTUNREACH) {
		return "host unreachable"
	}
	if errors.Is(err, syscall.ECONNRESET) {
		return "connection reset"
	}
	var certificateErr *tls.CertificateVerificationError
	var recordErr tls.RecordHeaderError
	if errors.As(err, &certificateErr) || errors.As(err, &recordErr) {
		return "TLS handshake failed"
	}
	var operationErr *net.OpError
	if errors.As(err, &operationErr) {
		return "network connection failed"
	}
	return "request failed"
}

// Health checks MCP protocol initialization readiness. Authentication health
// is a separate package-declared signal handled by WaitForAuthenticated.
func Health(ctx context.Context, endpoint, transport string) error {
	return health(ctx, endpoint, transport, nil, true, false)
}

// HealthWithHeaders checks MCP protocol readiness while including registration
// headers. Redirects are never followed because headers may contain credentials.
func HealthWithHeaders(ctx context.Context, endpoint, transport string, headers http.Header) error {
	return health(ctx, endpoint, transport, headers, false, true)
}

func health(ctx context.Context, endpoint, transport string, headers http.Header, followRedirects, useProxyFromEnvironment bool) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	method := http.MethodPost
	var body io.Reader = bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"aact","version":"0.1"}}}`)
	if transport == "sse" {
		method = http.MethodGet
		body = nil
	}
	request, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	for name, values := range headers {
		for _, value := range values {
			request.Header.Add(name, value)
		}
	}
	httpTransport := &http.Transport{}
	if useProxyFromEnvironment {
		httpTransport.Proxy = http.ProxyFromEnvironment
	}
	client := &http.Client{Transport: httpTransport, Timeout: 2 * time.Second}
	if !followRedirects {
		client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	}
	defer client.CloseIdleConnections()
	response, err := client.Do(request)
	if err != nil {
		return safeHealthTransportError(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		if response.StatusCode == http.StatusUnauthorized {
			return fmt.Errorf("MCP health HTTP %d: %w", response.StatusCode, ErrMCPUnauthorized)
		}
		return fmt.Errorf("MCP health HTTP %d", response.StatusCode)
	}
	if transport == "sse" {
		if !strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream") {
			return errors.New("MCP SSE content type missing")
		}
		scanner := bufio.NewScanner(response.Body)
		scanner.Buffer(make([]byte, 4096), 1<<20)
		var messagesEndpoint string
		for {
			event, data, eventErr := readSSEEvent(scanner)
			if eventErr != nil {
				if errors.Is(eventErr, io.EOF) && scanner.Err() != nil {
					return scanner.Err()
				}
				return errors.New("MCP SSE endpoint event missing")
			}
			if event == "endpoint" {
				messagesEndpoint, err = resolveSSEMessageEndpoint(response.Request.URL, strings.Join(data, "\n"))
				if err != nil {
					return err
				}
				break
			}
		}
		postRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, messagesEndpoint, bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"aact","version":"0.1"}}}`))
		if err != nil {
			return errors.New("could not create MCP SSE initialize request")
		}
		postRequest.Header.Set("Content-Type", "application/json")
		postRequest.Header.Set("Accept", "application/json, text/event-stream")
		for name, values := range headers {
			for _, value := range values {
				postRequest.Header.Add(name, value)
			}
		}
		postResponse, err := client.Do(postRequest)
		if err != nil {
			return safeHealthTransportError(err)
		}
		postResponse.Body.Close()
		if postResponse.StatusCode < http.StatusOK || postResponse.StatusCode >= http.StatusMultipleChoices {
			return fmt.Errorf("MCP SSE initialize HTTP %d", postResponse.StatusCode)
		}
		for {
			_, data, eventErr := readSSEEvent(scanner)
			if eventErr != nil {
				if errors.Is(eventErr, io.EOF) && scanner.Err() != nil {
					return scanner.Err()
				}
				return errors.New("MCP initialize returned invalid response")
			}
			if initializeResponse([]byte(strings.Join(data, "\n"))) {
				return nil
			}
		}
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return err
	}
	if initializeResponse(data) {
		return nil
	}
	if strings.HasPrefix(strings.ToLower(response.Header.Get("Content-Type")), "text/event-stream") {
		scanner := bufio.NewScanner(bytes.NewReader(data))
		scanner.Buffer(make([]byte, 4096), 1<<20)
		for {
			event, payload, eventErr := readSSEEvent(scanner)
			if eventErr != nil {
				return errors.New("MCP initialize returned invalid response")
			}
			if event == "message" && initializeResponse([]byte(strings.Join(payload, "\n"))) {
				return nil
			}
		}
	}
	return errors.New("MCP initialize returned invalid response")
}

func readSSEEvent(scanner *bufio.Scanner) (string, []string, error) {
	var event string
	var data []string
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if event != "" || len(data) != 0 {
				return event, data, nil
			}
			continue
		}
		if strings.HasPrefix(line, "event:") {
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		} else if strings.HasPrefix(line, "data:") {
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	if err := scanner.Err(); err != nil {
		return "", nil, err
	}
	return "", nil, io.EOF
}

func resolveSSEMessageEndpoint(streamURL *url.URL, eventData string) (string, error) {
	endpoint, err := url.Parse(strings.TrimSpace(eventData))
	if err != nil || endpoint == nil || endpoint.User != nil || endpoint.Fragment != "" || endpoint.RawFragment != "" {
		return "", errors.New("MCP SSE endpoint event contained an invalid message URL")
	}
	target := streamURL.ResolveReference(endpoint)
	if !strings.EqualFold(target.Scheme, streamURL.Scheme) || !strings.EqualFold(target.Host, streamURL.Host) || target.User != nil {
		return "", errors.New("MCP SSE message endpoint must stay on the stream origin")
	}
	return target.String(), nil
}

func initializeResponse(data []byte) bool {
	var response struct {
		ID     json.RawMessage `json:"id"`
		Result map[string]any  `json:"result"`
		Error  any             `json:"error"`
	}
	return json.Unmarshal(data, &response) == nil && string(response.ID) == "1" && response.Error == nil && response.Result != nil && response.Result["protocolVersion"] != nil
}

func validateHealthPath(value string) error {
	parsed, err := url.Parse(value)
	if err != nil || !strings.HasPrefix(value, "/") || strings.HasPrefix(value, "//") || parsed.IsAbs() || parsed.Host != "" || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || parsed.RawFragment != "" || strings.Contains(value, `\`) || strings.Contains(value, "#") {
		return errors.New("health path must be an absolute path without origin, query, or fragment")
	}
	for _, segment := range strings.Split(parsed.Path, "/") {
		if segment == "." || segment == ".." {
			return errors.New("health path must not escape its origin path")
		}
	}
	return nil
}

func resolveHealthURL(instanceURL, healthPath string) (string, error) {
	if err := validateHealthPath(healthPath); err != nil {
		return "", err
	}
	base, err := url.Parse(instanceURL)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" || base.User != nil {
		return "", errors.New("owned MCP instance has an invalid HTTP URL")
	}
	path, err := url.Parse(healthPath)
	if err != nil {
		return "", errors.New("health path is invalid")
	}
	base.Path = path.Path
	base.RawPath = path.RawPath
	base.RawQuery = ""
	base.ForceQuery = false
	base.Fragment = ""
	base.RawFragment = ""
	return base.String(), nil
}

func checkAuthenticated(ctx context.Context, client *http.Client, instanceURL, healthPath string, headers http.Header) (bool, error) {
	endpoint, err := resolveHealthURL(instanceURL, healthPath)
	if err != nil {
		return false, err
	}
	if client == nil {
		client = http.DefaultClient
	}
	probeClient := *client
	probeClient.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false, errors.New("could not create MCP health request")
	}
	for name, values := range headers {
		for _, value := range values {
			request.Header.Add(name, value)
		}
	}
	response, err := probeClient.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, safeHealthTransportError(err)
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		return false, fmt.Errorf("MCP health endpoint returned HTTP %d", response.StatusCode)
	}
	body, readErr := io.ReadAll(io.LimitReader(response.Body, healthBodyLimit+1))
	response.Body.Close()
	if readErr != nil || len(body) > healthBodyLimit {
		return false, errors.New("MCP health response was unreadable or too large")
	}
	var payload struct {
		Authenticated *bool `json:"authenticated"`
	}
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&payload); err != nil || payload.Authenticated == nil {
		return false, errors.New("MCP health response must contain a boolean authenticated field")
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return false, errors.New("MCP health response must contain exactly one JSON object")
	}
	return *payload.Authenticated, nil
}

// CheckAuthentication reads a declared health endpoint once. A false value is
// a valid observation, distinct from a transport or response error.
func CheckAuthentication(ctx context.Context, instanceURL, healthPath string) (bool, error) {
	return CheckAuthenticationWithHeaders(ctx, instanceURL, healthPath, nil)
}

// CheckAuthenticationWithHeaders reads the declared authentication signal once.
func CheckAuthenticationWithHeaders(ctx context.Context, instanceURL, healthPath string, headers http.Header) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return checkAuthenticated(ctx, http.DefaultClient, instanceURL, healthPath, headers)
}

func waitForAuthenticated(ctx context.Context, client *http.Client, instanceURL, healthPath string, headers http.Header, interval time.Duration) error {
	if interval <= 0 {
		interval = time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, healthWaitLimit)
	defer cancel()
	for {
		authenticated, err := checkAuthenticated(ctx, client, instanceURL, healthPath, headers)
		if err != nil {
			return err
		}
		if authenticated {
			return nil
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
func WaitForAuthenticated(ctx context.Context, instanceURL, healthPath string, headers http.Header) error {
	return waitForAuthenticated(ctx, http.DefaultClient, instanceURL, healthPath, headers, time.Second)
}

// WaitForAuthentication waits for a declared health endpoint to become
// reachable, then returns its current authentication value. A valid false
// response is ready and returns immediately; only transport failures are
// retried during startup.
func WaitForAuthentication(ctx context.Context, instanceURL, healthPath string, headers http.Header) (bool, error) {
	return waitForAuthentication(ctx, http.DefaultClient, instanceURL, healthPath, headers, 200*time.Millisecond, healthStartupWaitLimit, false)
}

// WaitForBrowserAuthentication allows time for the running MCP to complete a
// browser login before treating its authentication health as unavailable.
func WaitForBrowserAuthentication(ctx context.Context, instanceURL, healthPath string, headers http.Header) (bool, error) {
	return waitForAuthentication(ctx, http.DefaultClient, instanceURL, healthPath, headers, 200*time.Millisecond, 3*time.Minute, false)
}

// WaitForUpgradeAuthentication gives a replacement its startup window to
// authenticate, including services whose health endpoint appears before their
// underlying MCP server is ready.
func WaitForUpgradeAuthentication(ctx context.Context, instanceURL, healthPath string, headers http.Header) (bool, error) {
	return waitForAuthentication(ctx, http.DefaultClient, instanceURL, healthPath, headers, time.Second, healthStartupWaitLimit, true)
}

func waitForAuthentication(parent context.Context, client *http.Client, instanceURL, healthPath string, headers http.Header, interval, limit time.Duration, retryUnauthenticated bool) (bool, error) {
	if interval <= 0 {
		interval = 200 * time.Millisecond
	}
	if limit <= 0 {
		limit = healthStartupWaitLimit
	}
	ctx, cancel := context.WithTimeout(parent, limit)
	defer cancel()
	for {
		authenticated, err := checkAuthenticated(ctx, client, instanceURL, healthPath, headers)
		if err == nil {
			if authenticated || !retryUnauthenticated {
				return authenticated, nil
			}
		} else {
			var transportErr healthTransportError
			if !errors.As(err, &transportErr) {
				return false, err
			}
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			if err == nil && parent.Err() == nil {
				return false, nil
			}
			return false, ctx.Err()
		case <-timer.C:
		}
	}
}
