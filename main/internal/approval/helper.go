package approval

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"
)

// Helper serializes native prompts across all paired daemons. Closing the
// helper context retracts prompts and ends queued requests.
type Helper struct {
	ctx       context.Context
	key       ed25519.PrivateKey
	id, epoch string
	trust     func(string) (Peer, bool)
	prompt    func(context.Context, string) Outcome

	mu     sync.Mutex
	jobs   map[helperRequest]*promptJob
	queue  []*promptJob
	active int
	wake   chan struct{}
}

type helperRequest struct{ daemon, id string }

type promptJob struct {
	daemon, digest, message string
	ctx                     context.Context
	cancel                  context.CancelFunc
	done                    chan struct{}
	outcome                 Outcome
	finished                time.Time
	leaseUntil              time.Time
	lease                   *time.Timer
	started                 bool
}

func NewHelper(ctx context.Context, key ed25519.PrivateKey, trust func(string) (Peer, bool), prompt func(context.Context, string) Outcome) (*Helper, error) {
	if len(key) != ed25519.PrivateKeySize || trust == nil || prompt == nil {
		return nil, errors.New("approval helper requires an identity, trust lookup and prompt")
	}
	key = slices.Clone(key)
	helper := &Helper{ctx: ctx, key: key, id: KeyID(key.Public().(ed25519.PublicKey)), epoch: randomID(), trust: trust, prompt: prompt,
		jobs: make(map[helperRequest]*promptJob), wake: make(chan struct{}, 1)}
	go helper.run()
	return helper, nil
}

func (h *Helper) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != HelperPath || r.URL.RawQuery != "" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	setBodyDeadline(w)
	data, err := readBody(r.Body)
	if err != nil {
		http.Error(w, "invalid approval message body", http.StatusBadRequest)
		return
	}
	req, peer, err := verifyFrame(string(data), h.id, h.trust)
	if err != nil {
		http.Error(w, "untrusted approval message", http.StatusUnauthorized)
		return
	}
	if req.Kind != "hello" && req.Epoch != h.epoch {
		http.Error(w, "approval helper identity epoch changed", http.StatusConflict)
		return
	}
	result, ok := h.handle(r.Context(), req, peer)
	if !ok {
		http.Error(w, "invalid approval request", http.StatusBadRequest)
		return
	}
	if r.Context().Err() != nil {
		return
	}
	if current, ok := h.trust(req.From); !ok || !current.Key.Equal(peer.Key) {
		http.Error(w, "untrusted approval message", http.StatusUnauthorized)
		return
	}

	reply := newFrame(req.Kind, req.From)
	reply.Nonce, reply.Epoch, reply.ID, reply.Digest, reply.Outcome = req.Nonce, h.epoch, req.ID, req.Digest, result
	w.Header().Set("Content-Type", "application/jose")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = fmt.Fprint(w, reply.sign(h.key))
}

func (h *Helper) handle(ctx context.Context, req frame, peer Peer) (Outcome, bool) {
	if req.Outcome != "" {
		return "", false
	}
	if req.Kind == "hello" {
		return Pending, req.Operation == nil && req.Epoch == "" && req.ID == "" && req.Digest == ""
	}
	if !validID(req.ID) || !validDigest(req.Digest) {
		return "", false
	}
	if req.Kind == "submit" {
		op := req.Operation
		if op == nil || op.ID != req.ID || !validDescription(op.Description) || !validDescription(op.Instance) || op.digest() != req.Digest ||
			(op.Digest != "" && !validDigest(op.Digest)) || (op.DisplayLabel != "" && !validDescription(op.DisplayLabel)) || op.Created.Before(time.Now().Add(-maxFrameAge-clockSkew)) || op.Created.After(time.Now().Add(clockSkew)) {
			return "", false
		}
	} else if req.Operation != nil || (req.Kind != "poll" && req.Kind != "cancel") {
		return "", false
	}

	if req.Kind == "submit" && time.Since(time.Unix(req.Issued, 0)) >= leaseDuration {
		return Unavailable, true
	}

	id := helperRequest{daemon: req.From, id: req.ID}
	h.mu.Lock()
	job := h.jobs[id]
	if job != nil && job.digest != req.Digest {
		h.mu.Unlock()
		return "", false
	}
	if job != nil && job.outcome == Pending && !time.Now().Before(job.leaseUntil) {
		h.finish(job, Cancelled)
	}
	if job == nil {
		if req.Kind == "poll" || h.ctx.Err() != nil {
			h.mu.Unlock()
			return Unavailable, true
		}
		now := time.Now()
		for id, job := range h.jobs {
			if !job.finished.IsZero() && now.Sub(job.finished) > maxFrameAge+2*clockSkew {
				delete(h.jobs, id)
			}
		}
		if len(h.jobs) >= maxStored || (req.Kind == "submit" && h.active >= maxPending) {
			h.mu.Unlock()
			return Unavailable, true
		}
		jobCtx, cancel := context.WithCancel(h.ctx)
		job = &promptJob{daemon: req.From, digest: req.Digest, ctx: jobCtx, cancel: cancel, done: make(chan struct{}), outcome: Pending}
		h.jobs[id] = job
		h.active++
		if req.Kind == "submit" {
			label := peer.Label
			if !validDescription(label) {
				label = req.From
			}
			requester := req.Operation.DisplayLabel
			if requester == "" {
				requester = req.Operation.Instance
			}
			job.message = fmt.Sprintf("%s / %s: %s", label, requester, req.Operation.Description)
			h.queue = append(h.queue, job)
			select {
			case h.wake <- struct{}{}:
			default:
			}
		}
	}
	if req.Kind == "cancel" {
		h.finish(job, Cancelled)
	} else if job.outcome == Pending {
		h.renew(job, req)
	}
	outcome := job.outcome
	h.mu.Unlock()
	if req.Kind != "poll" || outcome != Pending {
		return outcome, true
	}

	// Brief signed polls prove the helper is still reachable and let us bound
	// lost HTTP connections without setting a limit on a continuing prompt.
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-job.done:
	case <-timer.C:
	case <-ctx.Done():
	case <-h.ctx.Done():
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return job.outcome, true
}

func (h *Helper) renew(job *promptJob, req frame) {
	// Replaying the same token cannot extend the lease past its original end.
	until := time.Unix(req.Issued, 0).Add(leaseDuration)
	if !until.After(job.leaseUntil) {
		return
	}
	job.leaseUntil = until
	if job.lease != nil {
		job.lease.Stop()
	}
	job.lease = time.AfterFunc(time.Until(until), func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if !time.Now().Before(job.leaseUntil) {
			h.finish(job, Cancelled)
		}
	})
}

func (h *Helper) finish(job *promptJob, outcome Outcome) {
	if job.outcome != Pending {
		return
	}
	job.outcome = outcome
	job.finished = time.Now()
	if job.lease != nil {
		job.lease.Stop()
	}
	job.cancel()
	close(job.done)
	h.active--
	if !job.started {
		if index := slices.Index(h.queue, job); index >= 0 {
			h.queue = slices.Delete(h.queue, index, index+1)
		}
	}
}

func (h *Helper) run() {
	for {
		select {
		case <-h.ctx.Done():
			h.mu.Lock()
			for _, job := range h.jobs {
				h.finish(job, Cancelled)
			}
			h.mu.Unlock()
			return
		case <-h.wake:
			for {
				h.mu.Lock()
				if len(h.queue) == 0 || h.ctx.Err() != nil {
					h.mu.Unlock()
					break
				}
				job := h.queue[0]
				h.queue = slices.Delete(h.queue, 0, 1)
				job.started = true
				h.mu.Unlock()

				if job.ctx.Err() != nil {
					continue
				}

				if peer, ok := h.trust(job.daemon); !ok || KeyID(peer.Key) != job.daemon {
					h.mu.Lock()
					h.finish(job, Unavailable)
					h.mu.Unlock()
					continue
				}
				if job.ctx.Err() != nil {
					continue
				}
				outcome := h.prompt(job.ctx, job.message)
				switch outcome {
				case Approved, Denied, Failed, Unavailable, Cancelled, TimedOut:
				default:
					outcome = Failed
				}
				h.mu.Lock()
				if !time.Now().Before(job.leaseUntil) {
					outcome = Cancelled
				}
				h.finish(job, outcome)
				h.mu.Unlock()
			}
		}
	}
}
