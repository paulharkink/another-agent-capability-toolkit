package approval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/daemon"
)

const maxSnapshotBody = 1 << 20

// Client uses the authenticated AACT daemon API. A lost connection can be
// retried with the same request ID and last observed revision.
type Client struct {
	address, token string
	http           *http.Client
}

type statusError int

func (e statusError) Error() string {
	return fmt.Sprintf("daemon approval API returned HTTP %d", int(e))
}

// StatusCode returns zero for failures that lack an HTTP status.
func StatusCode(err error) int {
	var status statusError
	if errors.As(err, &status) {
		return int(status)
	}
	return 0
}

func NewClient(address, certificate, token string) (*Client, error) {
	base, err := endpoint(address, Path, true)
	if err != nil {
		return nil, err
	}
	if token == "" {
		return nil, errors.New("approval daemon token is required")
	}
	client, err := daemon.NewPinnedHTTPClient(address, certificate)
	if err != nil {
		return nil, err
	}
	return &Client{address: base, token: token, http: client}, nil
}

func (c *Client) Submit(ctx context.Context, input Request) (Snapshot, error) {
	data, err := json.Marshal(input)
	if err != nil {
		return Snapshot{}, err
	}
	snapshot, err := c.call(ctx, http.MethodPost, c.address, input.ID, bytes.NewReader(data))
	if err == nil && snapshot.Digest != input.Digest {
		return Snapshot{}, statusError(http.StatusBadGateway)
	}
	return snapshot, err
}

func (c *Client) Wait(ctx context.Context, id string, after uint64) (Snapshot, error) {
	if !validID(id) {
		return Snapshot{}, statusError(http.StatusBadRequest)
	}
	return c.call(ctx, http.MethodGet, c.address+"/"+id+"?after="+strconv.FormatUint(after, 10), id, nil)
}

func (c *Client) Cancel(ctx context.Context, id string) (Snapshot, error) {
	if !validID(id) {
		return Snapshot{}, statusError(http.StatusBadRequest)
	}
	return c.call(ctx, http.MethodDelete, c.address+"/"+id, id, nil)
}

func (c *Client) call(ctx context.Context, method, address, id string, body io.Reader) (Snapshot, error) {
	request, err := http.NewRequestWithContext(ctx, method, address, body)
	if err != nil {
		return Snapshot{}, err
	}
	request.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := c.http.Do(request)
	if err != nil {
		return Snapshot{}, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return Snapshot{}, statusError(response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxSnapshotBody+1))
	if err != nil {
		return Snapshot{}, err
	}
	var snapshot Snapshot
	if len(data) > maxSnapshotBody || decodeJSON(bytes.NewReader(data), &snapshot) != nil || snapshot.ID != id || snapshot.Revision == 0 {
		return Snapshot{}, statusError(http.StatusBadGateway)
	}
	switch snapshot.Outcome {
	case Pending, Approved, Denied, Failed, Unavailable, Cancelled, TimedOut, IdentityMismatch:
		return snapshot, nil
	default:
		return Snapshot{}, statusError(http.StatusBadGateway)
	}
}
