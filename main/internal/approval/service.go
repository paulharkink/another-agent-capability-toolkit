package approval

import (
	"context"
	"crypto/ed25519"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/daemon"
)

// Service owns approval requests independently of individual HTTP callers.
type Service struct {
	ctx       context.Context
	helpers   func() ([]Target, error)
	transport *helperTransport

	mu       sync.Mutex
	requests map[string]*approvalRequest
	active   int
}

type approvalRequest struct {
	owner     daemon.ClientIdentity
	operation operation
	ctx       context.Context
	stop      context.CancelFunc
	changed   chan struct{}
	snapshot  Snapshot
	settled   time.Time
}

func (req *approvalRequest) ownedBy(client daemon.ClientIdentity) bool {
	return req.owner.Instance == client.Instance && req.owner.ContainerID == client.ContainerID
}

func NewService(ctx context.Context, key ed25519.PrivateKey, helpers func() ([]Target, error), client *http.Client) (*Service, error) {
	if helpers == nil {
		return nil, errors.New("approval service requires a helper lookup")
	}
	transport, err := newHelperTransport(key, client)
	if err != nil {
		return nil, err
	}
	return &Service{ctx: ctx, helpers: helpers, transport: transport, requests: make(map[string]*approvalRequest)}, nil
}

func (s *Service) Register(host *daemon.Host) error {
	if err := host.Register("approvals", Path, http.HandlerFunc(s.submit)); err != nil {
		return err
	}
	return host.Register("approval-request", Path+"/{id}", http.HandlerFunc(s.request))
}

func (s *Service) submit(w http.ResponseWriter, r *http.Request) {
	owner, ok := daemon.ClientFromContext(r.Context())
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var input Request
	setBodyDeadline(w)
	decodeErr := decodeJSON(http.MaxBytesReader(w, r.Body, maxBody), &input)
	token, valid := decodeID(input.ID)
	if decodeErr != nil || !valid || !validDescription(input.Description) ||
		(input.Digest != "" && !validDigest(input.Digest)) || !validDescription(owner.Instance) {
		http.Error(w, "invalid approval request", http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	now := time.Now()
	for id, req := range s.requests {
		// Keep records through the admission skew so that a future-dated ID
		// cannot become eligible for a second submission after pruning.
		if !req.settled.IsZero() && now.Sub(req.settled) > retention+clockSkew {
			delete(s.requests, id)
		}
	}
	req := s.requests[input.ID]
	if req != nil {
		snapshot := req.snapshot
		sameOwner := req.ownedBy(owner)
		sameInput := req.operation.Request == input
		s.mu.Unlock()
		if !sameOwner {
			http.NotFound(w, r)
			return
		}
		if !sameInput {
			http.Error(w, "approval request ID is already in use", http.StatusConflict)
			return
		}
		writeSnapshot(w, snapshot)
		return
	}
	// Check freshness only on admission. Retrying an existing request must
	// work even after its original admission window has ended.
	issued := time.Unix(int64(binary.BigEndian.Uint64(token)), 0)
	if issued.Before(now.Add(-retention)) || issued.After(now.Add(clockSkew)) {
		s.mu.Unlock()
		http.Error(w, "approval request ID is outside its admission window", http.StatusBadRequest)
		return
	}
	if s.ctx.Err() != nil || s.active >= maxPending || len(s.requests) >= maxStored {
		s.mu.Unlock()
		http.Error(w, "approval request capacity reached", http.StatusServiceUnavailable)
		return
	}
	ctx, stop := context.WithCancel(s.ctx)
	snapshot := Snapshot{ID: input.ID, Digest: input.Digest, Outcome: Pending, Revision: 1}
	label := owner.DisplayLabel
	if !validDescription(label) {
		label = ""
	}
	req = &approvalRequest{owner: owner, operation: operation{Request: input, Instance: owner.Instance, DisplayLabel: label, Created: now.UTC()},
		ctx: ctx, stop: stop, changed: make(chan struct{}), snapshot: snapshot}
	s.requests[input.ID] = req
	s.active++
	s.mu.Unlock()
	go s.coordinate(req)
	writeSnapshot(w, snapshot)
}

func (s *Service) request(w http.ResponseWriter, r *http.Request) {
	owner, ok := daemon.ClientFromContext(r.Context())
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	id := r.PathValue("id")
	if !validID(id) {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodDelete {
		w.Header().Set("Allow", "GET, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	after := uint64(0)
	if value := r.URL.Query().Get("after"); value != "" {
		parsed, err := strconv.ParseUint(value, 10, 64)
		if err != nil {
			http.Error(w, "invalid approval revision", http.StatusBadRequest)
			return
		}
		after = parsed
	}
	s.mu.Lock()
	req := s.requests[id]
	if req == nil || !req.ownedBy(owner) || (!req.settled.IsZero() && time.Since(req.settled) > retention) {
		s.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodDelete {
		s.finish(req, Cancelled)
	}
	snapshot, changed := req.snapshot, req.changed
	s.mu.Unlock()
	if snapshot.Outcome == Pending && snapshot.Revision <= after {
		// A bounded HTTP exchange does not expire the request or its native prompts.
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		select {
		case <-r.Context().Done():
			return
		case <-s.ctx.Done():
			return
		case <-changed:
		case <-timer.C:
		}
		s.mu.Lock()
		snapshot = req.snapshot
		s.mu.Unlock()
	}
	writeSnapshot(w, snapshot)
}

func writeSnapshot(w http.ResponseWriter, snapshot Snapshot) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(snapshot)
}

func (s *Service) finish(req *approvalRequest, outcome Outcome) {
	if req.snapshot.Outcome != Pending {
		return
	}
	req.snapshot.Outcome = outcome
	req.settled = time.Now()
	s.active--
	req.stop()
	s.notify(req)
}

func (s *Service) notify(req *approvalRequest) {
	req.snapshot.Revision++
	close(req.changed)
	req.changed = make(chan struct{})
}

type targetEvent struct {
	index        int
	outcome      Outcome
	signed       bool
	disconnected bool
}

func (s *Service) coordinate(req *approvalRequest) {
	targets, err := s.helpers()
	if err != nil || len(targets) > maxHelpers || len(targets) == 0 {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.finish(req, Unavailable)
		return
	}
	events := make(chan targetEvent, 2*len(targets))
	connected := make([]bool, len(targets))
	for i, target := range targets {
		if len(target.Key) == ed25519.PublicKeySize {
			target.Key = slices.Clone(target.Key)
		}
		go s.transport.watchTarget(req.ctx, req.operation, target, func(event targetEvent) {
			event.index = i
			events <- event
		})
	}
	remaining := len(targets)
	final := Unavailable
	lastParticipantDisconnected := false
	for remaining > 0 {
		select {
		case <-req.ctx.Done():
			s.mu.Lock()
			s.finish(req, Cancelled)
			s.mu.Unlock()
			return
		case event := <-events:
			s.mu.Lock()
			if req.snapshot.Outcome != Pending {
				s.mu.Unlock()
				return
			}
			if event.outcome == Pending {
				connected[event.index] = true
				s.mu.Unlock()
				continue
			}
			remaining--
			connected[event.index] = false
			if event.outcome == Approved || event.outcome == Denied {
				s.finish(req, event.outcome)
				s.mu.Unlock()
				return
			}
			if event.disconnected {
				update := Disconnect{Helper: targetLabel(targets[event.index]), Remaining: make([]string, 0)}
				for index, active := range connected {
					if active {
						update.Remaining = append(update.Remaining, targetLabel(targets[index]))
					}
				}
				if event.outcome == IdentityMismatch {
					update.Reason = IdentityMismatch
				}
				req.snapshot.Updates = append(req.snapshot.Updates, update)
				s.notify(req)
				lastParticipantDisconnected = true
			} else {
				if event.signed {
					lastParticipantDisconnected = false
				}
				if outcomeRank(event.outcome) > outcomeRank(final) {
					final = event.outcome
				}
			}
			if remaining == 0 {
				if lastParticipantDisconnected {
					final = Cancelled
				}
				s.finish(req, final)
			}
			s.mu.Unlock()
		}
	}
}

func targetLabel(target Target) string {
	if validDescription(target.Label) {
		return target.Label
	}
	return KeyID(target.Key)
}

func outcomeRank(outcome Outcome) int {
	switch outcome {
	case Cancelled:
		return 5
	case Failed:
		return 4
	case TimedOut:
		return 3
	case IdentityMismatch:
		return 2
	default:
		return 1
	}
}
