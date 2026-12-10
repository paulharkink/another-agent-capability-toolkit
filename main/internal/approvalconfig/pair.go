package approvalconfig

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const PairPath = "/v1/approval-pair"
const pairLifetime = 2 * time.Minute
const pairLimit = 4096

type offer struct {
	Daemon Pairing `json:"daemon"`
	Nonce  []byte  `json:"nonce"`
}

type transcript struct {
	Domain string  `json:"domain"`
	Offer  offer   `json:"offer"`
	Helper Pairing `json:"helper"`
	Nonce  []byte  `json:"nonce"`
}

type answer struct {
	Transcript transcript `json:"transcript"`
	Signature  []byte     `json:"signature"`
}

type confirmation struct {
	ID        string `json:"id"`
	Signature []byte `json:"signature"`
}

type ConfirmPairing func(ctx context.Context, label, code string) bool

type pendingPairing struct {
	transcript transcript
	end        time.Time
	confirmed  chan bool
	receipt    *confirmation
}

// PairingHandler accepts one exchange while a helper is explicitly in pairing
// mode. Both operators compare the same digest of the complete transcript.
func PairingHandler(parent context.Context, store Store, key ed25519.PrivateKey, label string, confirm ConfirmPairing) http.Handler {
	var mu sync.Mutex
	var pending *pendingPairing
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		switch r.URL.Path {
		case PairPath:
			var hello offer
			if !readPairJSON(w, r, &hello) || !validParticipant(hello.Daemon) || len(hello.Nonce) != 32 {
				http.Error(w, "invalid pairing offer", http.StatusBadRequest)
				return
			}
			mu.Lock()
			if pending != nil {
				mu.Unlock()
				http.Error(w, "pairing already attempted; restart helper pairing mode", http.StatusConflict)
				return
			}
			proof := transcript{
				Domain: "AACT helper pairing v1",
				Offer:  hello,
				Helper: Pairing{Key: key.Public().(ed25519.PublicKey), Label: label},
				Nonce:  nonce(),
			}
			job := &pendingPairing{transcript: proof, end: time.Now().Add(pairLifetime), confirmed: make(chan bool, 1)}
			pending = job
			mu.Unlock()
			go func() {
				ctx, cancel := context.WithDeadline(parent, job.end)
				defer cancel()
				job.confirmed <- confirm(ctx, hello.Daemon.Label, code(proof))
			}()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(answer{Transcript: proof, Signature: ed25519.Sign(key, pairingMessage("helper", proof))})
		case PairPath + "/confirm":
			var proof confirmation
			if !readPairJSON(w, r, &proof) {
				http.Error(w, "invalid pairing confirmation", http.StatusBadRequest)
				return
			}
			mu.Lock()
			job := pending
			mu.Unlock()
			if job == nil || time.Now().After(job.end) || proof.ID != transcriptID(job.transcript) ||
				!ed25519.Verify(job.transcript.Offer.Daemon.Key, pairingMessage("daemon-confirmation", job.transcript), proof.Signature) {
				http.Error(w, "pairing confirmation rejected", http.StatusForbidden)
				return
			}
			ctx, cancel := context.WithDeadline(r.Context(), job.end)
			defer cancel()
			select {
			case <-ctx.Done():
				http.Error(w, "pairing confirmation expired", http.StatusRequestTimeout)
			case ok := <-job.confirmed:
				// Serialize the save and replay the same receipt on retries.
				defer func() { job.confirmed <- ok }()
				if !ok {
					http.Error(w, "helper declined pairing", http.StatusForbidden)
					return
				}
				if ctx.Err() != nil || parent.Err() != nil {
					http.Error(w, "pairing confirmation expired", http.StatusRequestTimeout)
					return
				}
				if job.receipt == nil {
					if err := store.Save(job.transcript.Offer.Daemon); err != nil {
						http.Error(w, "could not save pairing", http.StatusInternalServerError)
						return
					}
					job.receipt = &confirmation{
						ID:        proof.ID,
						Signature: ed25519.Sign(key, pairingMessage("helper-commit", job.transcript)),
					}
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(job.receipt)
			}
		default:
			http.NotFound(w, r)
		}
	})
}

func Pair(ctx context.Context, key ed25519.PrivateKey, address, label string, confirm ConfirmPairing) (Pairing, error) {
	if len(key) != ed25519.PrivateKeySize || confirm == nil {
		return Pairing{}, errors.New("pairing requires a local identity and confirmation")
	}
	if _, err := HelperURL(address); err != nil {
		return Pairing{}, err
	}
	if !SafeLabel(label) {
		return Pairing{}, errors.New("invalid daemon label")
	}
	ctx, cancel := context.WithTimeout(ctx, pairLifetime)
	defer cancel()
	transport := http.DefaultTransport.(*http.Transport).Clone()
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	hello := offer{Daemon: Pairing{Key: key.Public().(ed25519.PublicKey), Label: label}, Nonce: nonce()}
	address = strings.TrimSuffix(address, "/")
	var response answer
	if err := postPair(ctx, client, address+PairPath, hello, &response); err != nil {
		return Pairing{}, err
	}
	proof := response.Transcript
	if proof.Domain != "AACT helper pairing v1" || !bytes.Equal(proof.Offer.Nonce, hello.Nonce) ||
		!bytes.Equal(proof.Offer.Daemon.Key, hello.Daemon.Key) || proof.Offer.Daemon.Label != label ||
		!validParticipant(proof.Offer.Daemon) || !validParticipant(proof.Helper) || len(proof.Nonce) != 32 ||
		!ed25519.Verify(proof.Helper.Key, pairingMessage("helper", proof), response.Signature) {
		return Pairing{}, errors.New("invalid signed helper pairing response")
	}
	if !confirm(ctx, proof.Helper.Label, code(proof)) {
		return Pairing{}, errors.New("pairing declined")
	}
	request := confirmation{ID: transcriptID(proof), Signature: ed25519.Sign(key, pairingMessage("daemon-confirmation", proof))}
	for {
		var receipt confirmation
		err := postPair(ctx, client, address+PairPath+"/confirm", request, &receipt)
		if err == nil {
			if receipt.ID != request.ID || !ed25519.Verify(proof.Helper.Key, pairingMessage("helper-commit", proof), receipt.Signature) {
				return Pairing{}, errors.New("invalid signed helper pairing receipt")
			}
			break
		}
		if !retryPairConfirmation(err) {
			return Pairing{}, err
		}
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return Pairing{}, ctx.Err()
		case <-timer.C:
		}
	}
	helper := proof.Helper
	helper.URL = address
	return helper, nil
}

func postPair(ctx context.Context, client *http.Client, address string, body, result any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(data))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("helper pairing returned HTTP %d", response.StatusCode)
	}
	d := json.NewDecoder(io.LimitReader(response.Body, pairLimit))
	d.DisallowUnknownFields()
	if err := d.Decode(result); err != nil {
		if retryPairConfirmation(err) {
			return err
		}
		return errors.New("invalid pairing response")
	}
	if err := d.Decode(new(any)); err != io.EOF {
		if retryPairConfirmation(err) {
			return err
		}
		return errors.New("invalid pairing response")
	}
	return nil
}

func retryPairConfirmation(err error) bool {
	var networkError *net.OpError
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &networkError)
}

func readPairJSON(w http.ResponseWriter, r *http.Request, out any) bool {
	defer r.Body.Close()
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, pairLimit))
	d.DisallowUnknownFields()
	return d.Decode(out) == nil && d.Decode(new(any)) == io.EOF
}

func validParticipant(p Pairing) bool {
	return len(p.Key) == ed25519.PublicKeySize && SafeLabel(p.Label) && p.URL == "" && !p.Local
}

func nonce() []byte {
	p := make([]byte, 32)
	_, _ = rand.Read(p)
	return p
}

func pairingMessage(role string, proof transcript) []byte {
	data, _ := json.Marshal(proof)
	return append([]byte("AACT pairing signature v1/"+role+"\x00"), data...)
}

func transcriptID(proof transcript) string {
	sum := sha256.Sum256(pairingMessage("compare", proof))
	return hex.EncodeToString(sum[:])
}

func code(proof transcript) string {
	digest := strings.ToUpper(transcriptID(proof)[:20])
	return strings.Join([]string{digest[:5], digest[5:10], digest[10:15], digest[15:]}, "-")
}
