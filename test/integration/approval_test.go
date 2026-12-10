package integration_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/approval"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/daemon"
)

func approvalKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func approvalTarget(t *testing.T, name string, key ed25519.PrivateKey, trusted ed25519.PrivateKey, prompt func(context.Context, string) approval.Outcome) (*httptest.Server, approval.Target) {
	t.Helper()
	peer := approval.Peer{Key: trusted.Public().(ed25519.PublicKey), Label: "Work daemon"}
	helper, err := approval.NewHelper(t.Context(), key, func(id string) (approval.Peer, bool) { return peer, id == approval.KeyID(peer.Key) }, prompt)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(helper)
	t.Cleanup(srv.Close)
	return srv, approval.Target{URL: srv.URL, Label: name, Key: key.Public().(ed25519.PublicKey)}
}

func approvalClient(t *testing.T, daemonKey ed25519.PrivateKey, targets func() ([]approval.Target, error), helperHTTP *http.Client, token string) (*approval.Client, *httptest.Server) {
	t.Helper()
	host := daemon.NewAuthenticatedHost(func(auth string) (daemon.ClientIdentity, bool) {
		switch auth {
		case "Bearer first":
			return daemon.ClientIdentity{Instance: "example MCP", ContainerID: "first"}, true
		case "Bearer second":
			return daemon.ClientIdentity{Instance: "example MCP", ContainerID: "second"}, true
		default:
			return daemon.ClientIdentity{}, false
		}
	})
	service, err := approval.NewService(t.Context(), daemonKey, targets, helperHTTP)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Register(host); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewTLSServer(host)
	t.Cleanup(srv.Close)
	return approvalClientFor(t, srv, token), srv
}

func approvalClientFor(t *testing.T, srv *httptest.Server, token string) *approval.Client {
	t.Helper()
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	client, err := approval.NewClient(srv.URL, string(cert), token)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func approvalRead[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for approval event")
		var v T
		return v
	}
}

func approvalWait(t *testing.T, client *approval.Client, snapshot approval.Snapshot) approval.Snapshot {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for snapshot.Outcome == approval.Pending {
		next, err := client.Wait(ctx, snapshot.ID, snapshot.Revision)
		if err != nil {
			t.Fatal(err)
		}
		snapshot = next
	}
	return snapshot
}

func TestApprovalResumeAndRetractOtherPrompt(t *testing.T) {
	daemonKey := approvalKey(t)
	messages := make(chan string, 2)
	decide := make(chan struct{})
	retracted := make(chan bool, 1)
	_, a := approvalTarget(t, "Mac", approvalKey(t), daemonKey, func(ctx context.Context, msg string) approval.Outcome {
		messages <- msg
		select {
		case <-decide:
			return approval.Approved
		case <-ctx.Done():
			return approval.Cancelled
		}
	})
	_, b := approvalTarget(t, "Windows", approvalKey(t), daemonKey, func(ctx context.Context, msg string) approval.Outcome {
		messages <- msg
		<-ctx.Done()
		retracted <- true
		return approval.Cancelled
	})
	client, srv := approvalClient(t, daemonKey, func() ([]approval.Target, error) { return []approval.Target{a, b}, nil }, nil, "first")
	request := approval.Request{ID: approval.NewRequestID(), Description: "Get deployments", Digest: strings.Repeat("a", 64)}
	pending, err := client.Submit(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if msg := approvalRead(t, messages); !strings.Contains(msg, "Work daemon") || !strings.Contains(msg, "example MCP") || !strings.Contains(msg, request.Description) {
			t.Fatalf("incomplete prompt %q", msg)
		}
	}
	interrupted, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := client.Wait(interrupted, pending.ID, pending.Revision); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected interrupted wait, got %v", err)
	}
	second := approvalClientFor(t, srv, "second")
	if _, err := second.Wait(t.Context(), pending.ID, 0); approval.StatusCode(err) != http.StatusNotFound {
		t.Fatalf("different owner read result: %v", err)
	}
	retry, err := client.Submit(t.Context(), request)
	if err != nil || retry.ID != pending.ID {
		t.Fatalf("retry result %+v, %v", retry, err)
	}
	changed := request
	changed.Description = "Change deployments"
	if _, err := client.Submit(t.Context(), changed); approval.StatusCode(err) != http.StatusConflict {
		t.Fatalf("changing an existing request gave %v", err)
	}
	close(decide)
	if result := approvalWait(t, client, retry); result.Outcome != approval.Approved || result.Digest != request.Digest {
		t.Fatalf("approval result %+v", result)
	}
	approvalRead(t, retracted)
}

func TestApprovalInitialUnavailableAndHelperIdentityMismatch(t *testing.T) {
	daemonKey := approvalKey(t)
	var prompts atomic.Int32
	srv, target := approvalTarget(t, "Mac", approvalKey(t), daemonKey, func(context.Context, string) approval.Outcome {
		if prompts.Add(1) == 1 {
			return approval.Denied
		}
		return approval.Failed
	})
	goodTarget := target
	target.Key = approvalKey(t).Public().(ed25519.PublicKey)
	targets := atomic.Pointer[[]approval.Target]{}
	client, _ := approvalClient(t, daemonKey, func() ([]approval.Target, error) {
		if value := targets.Load(); value != nil {
			return *value, nil
		}
		return nil, nil
	}, srv.Client(), "first")
	for _, scenario := range []struct {
		targets []approval.Target
		outcome approval.Outcome
	}{
		{nil, approval.Unavailable},
		{[]approval.Target{target}, approval.IdentityMismatch},
		{[]approval.Target{goodTarget}, approval.Denied},
		{[]approval.Target{goodTarget}, approval.Failed},
	} {
		targets.Store(&scenario.targets)
		request := approval.Request{ID: approval.NewRequestID(), Description: "Read a deployment"}
		snapshot, err := client.Submit(t.Context(), request)
		if err != nil {
			t.Fatal(err)
		}
		if result := approvalWait(t, client, snapshot); result.Outcome != scenario.outcome {
			t.Fatalf("want %s, got %+v", scenario.outcome, result)
		}
	}
	if prompts.Load() != 2 {
		t.Fatalf("unexpected prompt count %d", prompts.Load())
	}
}

func TestApprovalDisconnectUpdatesSurviveReconnect(t *testing.T) {
	for _, scenario := range []struct {
		last    approval.Outcome
		updates int
	}{{approval.Cancelled, 2}, {approval.Failed, 1}} {
		t.Run(string(scenario.last), func(t *testing.T) { approvalVerifyDisconnectUpdates(t, scenario.last, scenario.updates) })
	}
}

func approvalVerifyDisconnectUpdates(t *testing.T, last approval.Outcome, updates int) {
	t.Helper()
	daemonKey := approvalKey(t)
	prompts := make(chan bool, 2)
	hold := func(ctx context.Context, _ string) approval.Outcome {
		prompts <- true
		<-ctx.Done()
		return approval.Cancelled
	}
	s1, a := approvalTarget(t, "Mac", approvalKey(t), daemonKey, hold)
	fail := make(chan struct{})
	s2, b := approvalTarget(t, "Windows", approvalKey(t), daemonKey, func(ctx context.Context, _ string) approval.Outcome {
		prompts <- true
		select {
		case <-fail:
			return approval.Failed
		case <-ctx.Done():
			return approval.Cancelled
		}
	})
	polling := make(chan string, 2)
	var seen sync.Map
	watchPolls := approvalTransportFunc(func(req *http.Request) (*http.Response, error) {
		body, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(body)
		body.Close()
		if err != nil {
			return nil, err
		}
		if approvalWirePayload(t, data).Kind == "poll" {
			if _, already := seen.LoadOrStore(req.URL.Host, true); !already {
				polling <- req.URL.Host
			}
		}
		return http.DefaultTransport.RoundTrip(req)
	})
	client, _ := approvalClient(t, daemonKey, func() ([]approval.Target, error) { return []approval.Target{a, b}, nil }, &http.Client{Transport: watchPolls}, "first")
	request := approval.Request{ID: approval.NewRequestID(), Description: "Get deployments"}
	snap, err := client.Submit(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		approvalRead(t, prompts)
		approvalRead(t, polling)
	}
	s1.CloseClientConnections()
	s1.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for len(snap.Updates) == 0 {
		snap, err = client.Wait(ctx, snap.ID, snap.Revision)
		if err != nil {
			t.Fatal(err)
		}
	}
	if snap.Outcome != approval.Pending || snap.Updates[0].Helper != "Mac" || len(snap.Updates[0].Remaining) != 1 || snap.Updates[0].Remaining[0] != "Windows" {
		t.Fatalf("first disconnect %+v", snap)
	}
	if last == approval.Cancelled {
		s2.CloseClientConnections()
		s2.Close()
	} else {
		close(fail)
	}
	// Resume the initial wait cursor to retrieve the missed updates.
	snap, err = client.Wait(ctx, snap.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	snap = approvalWait(t, client, snap)
	if snap.Outcome != last || len(snap.Updates) != updates || (updates == 2 && (snap.Updates[1].Helper != "Windows" || len(snap.Updates[1].Remaining) != 0)) {
		t.Fatalf("final disconnect %+v", snap)
	}
}

func TestApprovalSignedExchangeThroughProxy(t *testing.T) {
	daemonKey, helperKey := approvalKey(t), approvalKey(t)
	messages := make(chan string, 1)
	var tamper atomic.Bool
	var releaseOnce sync.Once
	releaseTampered := make(chan struct{})
	server, target := approvalTarget(t, "Mac", helperKey, daemonKey, func(ctx context.Context, msg string) approval.Outcome {
		messages <- msg
		if tamper.Load() {
			select {
			case <-releaseTampered:
			case <-ctx.Done():
				return approval.Cancelled
			}
		}
		return approval.Approved
	})
	var submit atomic.Pointer[[]byte]
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read request", http.StatusBadRequest)
			return
		}
		signed := approvalWirePayload(t, raw)
		if signed.Kind == "submit" {
			submit.Store(&raw)
		}
		if signed.Kind == "poll" && tamper.Load() {
			releaseOnce.Do(func() { close(releaseTampered) })
		}
		request, err := http.NewRequestWithContext(r.Context(), http.MethodPost, server.URL+r.URL.Path, bytes.NewReader(raw))
		if err != nil {
			http.Error(w, "forward request", http.StatusBadGateway)
			return
		}
		reply, err := server.Client().Do(request)
		if err != nil {
			http.Error(w, "forward request", http.StatusBadGateway)
			return
		}
		defer reply.Body.Close()
		response, err := io.ReadAll(reply.Body)
		if err != nil {
			http.Error(w, "read response", http.StatusBadGateway)
			return
		}
		if reply.StatusCode == http.StatusOK && approvalWirePayload(t, response).Outcome == approval.Approved && tamper.Load() {
			// Change the signature without disturbing HTTP or the signed operation.
			index := bytes.LastIndexByte(response, '.') + 1
			response[index] ^= 1
		}
		w.WriteHeader(reply.StatusCode)
		_, _ = w.Write(response)
	}))
	t.Cleanup(proxy.Close)
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
	t.Cleanup(transport.CloseIdleConnections)
	target.URL = "http://paired-helper.test"
	client, _ := approvalClient(t, daemonKey, func() ([]approval.Target, error) { return []approval.Target{target}, nil }, &http.Client{Transport: transport}, "first")
	for _, scenario := range []struct {
		tamper bool
		want   approval.Outcome
	}{{false, approval.Approved}, {true, approval.Cancelled}} {
		tamper.Store(scenario.tamper)
		request := approval.Request{ID: approval.NewRequestID(), Description: "Read a deployment"}
		snapshot, err := client.Submit(t.Context(), request)
		if err != nil {
			t.Fatal(err)
		}
		approvalRead(t, messages)
		snapshot = approvalWait(t, client, snapshot)
		if snapshot.Outcome != scenario.want {
			t.Fatalf("want %s, got %+v", scenario.want, snapshot)
		}
		if scenario.tamper && (len(snapshot.Updates) != 1 || snapshot.Updates[0].Helper != "Mac" || snapshot.Updates[0].Reason != approval.IdentityMismatch) {
			t.Fatalf("tampered helper loss omitted the identity discrepancy: %+v", snapshot)
		}

	}

	original := submit.Load()
	if original == nil {
		t.Fatal("proxy did not observe a signed prompt")
	}
	replay, err := server.Client().Post(server.URL+approval.HelperPath, "application/jose", bytes.NewReader(*original))
	if err != nil {
		t.Fatal(err)
	}
	replay.Body.Close()
	if replay.StatusCode != http.StatusOK {
		t.Fatalf("idempotent replay returned HTTP %d", replay.StatusCode)
	}
	restarted, _ := approvalTarget(t, "Mac", helperKey, daemonKey, func(_ context.Context, msg string) approval.Outcome {
		messages <- msg
		return approval.Approved
	})
	replay, err = restarted.Client().Post(restarted.URL+approval.HelperPath, "application/jose", bytes.NewReader(*original))
	if err != nil {
		t.Fatal(err)
	}
	replay.Body.Close()
	if replay.StatusCode != http.StatusConflict {
		t.Fatalf("restart replay returned HTTP %d", replay.StatusCode)
	}
	select {
	case msg := <-messages:
		t.Fatalf("replayed prompt: %q", msg)
	case <-time.After(100 * time.Millisecond):
	}
}

type approvalWireMessage struct {
	Kind    string           `json:"kind"`
	Outcome approval.Outcome `json:"outcome"`
}

func approvalWirePayload(t *testing.T, raw []byte) approvalWireMessage {
	t.Helper()
	pieces := bytes.Split(raw, []byte{'.'})
	if len(pieces) != 3 {
		t.Error("expected a compact signed message")
		return approvalWireMessage{}
	}
	payload, err := base64.RawURLEncoding.DecodeString(string(pieces[1]))
	if err != nil {
		t.Error(err)
		return approvalWireMessage{}
	}
	var message approvalWireMessage
	if err := json.Unmarshal(payload, &message); err != nil {
		t.Error(err)
	}
	return message
}

type approvalTransportFunc func(*http.Request) (*http.Response, error)

func (f approvalTransportFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestApprovalHelperQueueIsSharedAndWithdrawalsRemoveQueuedPrompt(t *testing.T) {
	aKey, bKey, helperKey := approvalKey(t), approvalKey(t), approvalKey(t)
	a := approval.Peer{Key: aKey.Public().(ed25519.PublicKey), Label: "Daemon A"}
	b := approval.Peer{Key: bKey.Public().(ed25519.PublicKey), Label: "Daemon B"}
	peers := map[string]approval.Peer{approval.KeyID(a.Key): a, approval.KeyID(b.Key): b}
	active := make(chan string, 3)
	decision := make(chan struct{})
	helper, err := approval.NewHelper(t.Context(), helperKey, func(id string) (approval.Peer, bool) { peer, ok := peers[id]; return peer, ok }, func(ctx context.Context, msg string) approval.Outcome {
		active <- msg
		if strings.Contains(msg, a.Label) {
			select {
			case <-decision:
			case <-ctx.Done():
				return approval.Cancelled
			}
		}
		return approval.Denied
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewTLSServer(helper)
	t.Cleanup(srv.Close)
	target := approval.Target{URL: srv.URL, Label: "Shared helper", Key: helperKey.Public().(ed25519.PublicKey)}
	targets := func() ([]approval.Target, error) { return []approval.Target{target}, nil }
	clientA, _ := approvalClient(t, aKey, targets, srv.Client(), "first")
	events := make(chan string, 10)
	var firstPoll, cancel sync.Once
	record := approvalTransportFunc(func(req *http.Request) (*http.Response, error) {
		raw, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		payload, err := io.ReadAll(raw)
		raw.Close()
		if err != nil {
			return nil, err
		}
		reply, err := srv.Client().Transport.RoundTrip(req)
		if err == nil && reply.StatusCode == http.StatusOK {
			switch msg := approvalWirePayload(t, payload); msg.Kind {
			case "poll":
				firstPoll.Do(func() { events <- "queued" })
			case "cancel":
				cancel.Do(func() { events <- "withdrawn" })
			}
		}
		return reply, err
	})
	clientB, _ := approvalClient(t, bKey, targets, &http.Client{Transport: record}, "first")
	summit := func(client *approval.Client, description string) approval.Snapshot {
		t.Helper()
		snap, err := client.Submit(t.Context(), approval.Request{ID: approval.NewRequestID(), Description: description})
		if err != nil {
			t.Fatal(err)
		}
		return snap
	}
	one := summit(clientA, "First request")
	if msg := approvalRead(t, active); !strings.Contains(msg, a.Label) {
		t.Fatalf("wrong first prompt %q", msg)
	}
	two := summit(clientB, "Queued request")
	if event := approvalRead(t, events); event != "queued" {
		t.Fatalf("want queued, got %s", event)
	}
	if result, err := clientB.Cancel(t.Context(), two.ID); err != nil || result.Outcome != approval.Cancelled {
		t.Fatalf("withdraw %+v, %v", result, err)
	}
	if event := approvalRead(t, events); event != "withdrawn" {
		t.Fatalf("want withdrawn, got %s", event)
	}
	close(decision)
	if result := approvalWait(t, clientA, one); result.Outcome != approval.Denied {
		t.Fatalf("wrong first outcome %+v", result)
	}
	three := summit(clientB, "Next request")
	if msg := approvalRead(t, active); !strings.Contains(msg, b.Label) || !strings.Contains(msg, "Next request") {
		t.Fatalf("wrong second prompt %q", msg)
	}
	if result := approvalWait(t, clientB, three); result.Outcome != approval.Denied {
		t.Fatalf("wrong second outcome %+v", result)
	}
}

func TestApprovalRejectsStaleAndFutureSubmissionIDs(t *testing.T) {
	daemonKey := approvalKey(t)
	var calls atomic.Int32
	client, _ := approvalClient(t, daemonKey, func() ([]approval.Target, error) {
		calls.Add(1)
		return nil, nil
	}, nil, "first")
	now := time.Now()
	for _, issued := range []time.Time{now.Add(-time.Hour), now.Add(time.Hour)} {
		token := make([]byte, 24)
		binary.BigEndian.PutUint64(token, uint64(issued.Unix()))
		if _, err := rand.Read(token[8:]); err != nil {
			t.Fatal(err)
		}
		id := base64.RawURLEncoding.EncodeToString(token)
		_, err := client.Submit(t.Context(), approval.Request{ID: id, Description: "Read deployments"})
		if approval.StatusCode(err) != http.StatusBadRequest {
			t.Fatalf("unacceptable ID timestamp %v returned %v", issued, err)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("stale or future request started helper coordination")
	}
	id := approval.NewRequestID()
	snapshot, err := client.Submit(t.Context(), approval.Request{ID: id, Description: "Read deployments"})
	if err != nil {
		t.Fatal(err)
	}
	if snapshot = approvalWait(t, client, snapshot); snapshot.Outcome != approval.Unavailable || calls.Load() != 1 {
		t.Fatalf("fresh request was not processed: %+v", snapshot)
	}
}

func TestApprovalSimultaneousACKAndNACKStaySettled(t *testing.T) {
	daemonKey := approvalKey(t)
	releasePrompts := make(chan struct{})
	entered := make(chan bool, 2)
	respond := func(outcome approval.Outcome) func(context.Context, string) approval.Outcome {
		return func(ctx context.Context, _ string) approval.Outcome {
			entered <- true
			select {
			case <-releasePrompts:
				return outcome
			case <-ctx.Done():
				return approval.Cancelled
			}
		}
	}
	_, a := approvalTarget(t, "Mac", approvalKey(t), daemonKey, respond(approval.Approved))
	_, b := approvalTarget(t, "Windows", approvalKey(t), daemonKey, respond(approval.Denied))
	decisions := make(chan approval.Outcome, 2)
	releaseHTTP := make(chan struct{})
	transport := approvalTransportFunc(func(req *http.Request) (*http.Response, error) {
		reply, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(reply.Body)
		reply.Body.Close()
		if err != nil {
			return nil, err
		}
		if reply.StatusCode == http.StatusOK {
			outcome := approvalWirePayload(t, data).Outcome
			if outcome == approval.Approved || outcome == approval.Denied {
				decisions <- outcome
				select {
				case <-releaseHTTP:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			}
		}
		reply.Body = io.NopCloser(bytes.NewReader(data))
		return reply, nil
	})
	client, _ := approvalClient(t, daemonKey, func() ([]approval.Target, error) { return []approval.Target{a, b}, nil }, &http.Client{Transport: transport}, "first")
	request := approval.Request{ID: approval.NewRequestID(), Description: "Get deployments"}
	snapshot, err := client.Submit(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	approvalRead(t, entered)
	approvalRead(t, entered)
	close(releasePrompts)
	one, two := approvalRead(t, decisions), approvalRead(t, decisions)
	if one == two {
		t.Fatalf("expected two opposing valid helper outcomes, got %s twice", one)
	}
	close(releaseHTTP)
	winner := approvalWait(t, client, snapshot)
	if winner.Outcome != approval.Approved && winner.Outcome != approval.Denied {
		t.Fatalf("unexpected race outcome %+v", winner)
	}
	resumed, err := client.Submit(t.Context(), request)
	if err != nil || resumed.Outcome != winner.Outcome || resumed.Revision != winner.Revision {
		t.Fatalf("settled decision changed: first %+v, then %+v (%v)", winner, resumed, err)
	}
}
