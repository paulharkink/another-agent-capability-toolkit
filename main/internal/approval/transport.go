package approval

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
)

var errIdentity = errors.New("approval helper identity mismatch")

type helperTransport struct {
	key    ed25519.PrivateKey
	id     string
	client *http.Client
}

func newHelperTransport(key ed25519.PrivateKey, client *http.Client) (*helperTransport, error) {
	if len(key) != ed25519.PrivateKeySize {
		return nil, errors.New("approval transport requires an identity")
	}
	if client == nil {
		client = http.DefaultClient
	}
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	// Standard HTTP_PROXY, HTTPS_PROXY and NO_PROXY apply with the default transport.
	// Never forward signed authorization to a location selected by the remote peer.
	bounded := &http.Client{Transport: transport, Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	return &helperTransport{key: slices.Clone(key), id: KeyID(key.Public().(ed25519.PublicKey)), client: bounded}, nil
}

// Probe verifies the reachability and paired identity of a running helper.
func Probe(ctx context.Context, key ed25519.PrivateKey, target Target) error {
	transport, err := newHelperTransport(key, nil)
	if err != nil {
		return err
	}
	_, _, err = transport.hello(ctx, target)
	return err
}

// IsIdentityMismatch reports whether a helper identity failed verification.
func IsIdentityMismatch(err error) bool {
	return errors.Is(err, errIdentity)
}

func (s *helperTransport) hello(ctx context.Context, target Target) (string, frame, error) {
	address, err := endpoint(target.URL, HelperPath, false)
	if err != nil {
		return "", frame{}, err
	}
	if len(target.Key) != ed25519.PublicKeySize {
		return "", frame{}, errIdentity
	}
	result, err := s.exchange(ctx, address, target.Key, newFrame("hello", KeyID(target.Key)))
	if err != nil {
		return "", frame{}, err
	}
	if !validID(result.Epoch) || result.Outcome != Pending {
		return "", frame{}, errIdentity
	}
	return address, result, nil
}

func (s *helperTransport) watchTarget(ctx context.Context, op operation, target Target, report func(targetEvent)) {
	address, hello, err := s.hello(ctx, target)
	if err != nil {
		report(targetEvent{outcome: transportOutcome(err)})
		return
	}
	peer := KeyID(target.Key)
	digest := op.digest()
	request := func(kind string) frame {
		msg := newFrame(kind, peer)
		msg.Epoch, msg.ID, msg.Digest = hello.Epoch, op.ID, digest
		return msg
	}
	if ctx.Err() != nil {
		return
	}
	terminal := false
	defer func() {
		if !terminal {
			// A cancelled or interrupted connection may have delivered the prompt.
			// Send a separately signed retraction even when the exchange was lost.
			cancelCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, _ = s.exchange(cancelCtx, address, target.Key, request("cancel"))
		}
	}()
	submit := request("submit")
	submit.Operation = &op
	reply, err := s.exchange(ctx, address, target.Key, submit)
	if err != nil {
		report(targetEvent{outcome: transportOutcome(err)})
		return
	}
	if reply.Outcome != Pending {
		terminal = true
		report(targetEvent{outcome: reply.Outcome, signed: true})
		return
	}
	report(targetEvent{outcome: Pending, signed: true})
	for ctx.Err() == nil {
		reply, err = s.exchange(ctx, address, target.Key, request("poll"))
		if err != nil {
			if ctx.Err() == nil {
				report(targetEvent{outcome: transportOutcome(err), disconnected: true})
			}
			return
		}
		if reply.Outcome != Pending {
			terminal = true
			report(targetEvent{outcome: reply.Outcome, signed: true})
			return
		}
	}
}

func (s *helperTransport) exchange(ctx context.Context, address string, key ed25519.PublicKey, request frame) (frame, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, strings.NewReader(request.sign(s.key)))
	if err != nil {
		return frame{}, err
	}
	req.Header.Set("Content-Type", "application/jose")
	resp, err := s.client.Do(req)
	if err != nil {
		return frame{}, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return frame{}, errIdentity
	default:
		return frame{}, errors.New("approval helper HTTP exchange failed")
	}
	data, err := readBody(resp.Body)
	if err != nil {
		return frame{}, err
	}
	reply, _, err := verifyFrame(string(data), s.id, func(id string) (Peer, bool) {
		return Peer{Key: key}, id == request.To
	})
	if err != nil || reply.Kind != request.Kind || reply.ID != request.ID || reply.Digest != request.Digest || reply.Nonce != request.Nonce ||
		reply.Operation != nil || (request.Kind != "hello" && reply.Epoch != request.Epoch) {
		return frame{}, errIdentity
	}
	switch reply.Outcome {
	case Pending, Approved, Denied, Failed, Unavailable, Cancelled, TimedOut:
		return reply, nil
	default:
		return frame{}, errIdentity
	}
}

func transportOutcome(err error) Outcome {
	if IsIdentityMismatch(err) {
		return IdentityMismatch
	}
	return Unavailable
}
