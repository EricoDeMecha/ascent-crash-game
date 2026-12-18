// Package lease elects one leader per key through a JetStream key-value
// bucket, so exactly one engine runs each game.
//
// A leader holds its key by rewriting it every TTL/4, each time on the
// condition that the key is still at the revision it last wrote. The bucket
// expires keys TTL after their last write, so a leader that dies or loses
// NATS gives its key up within TTL. A standby polls Create, which succeeds
// only once the key is gone.
//
// A leader stops on its own after 2/3 of TTL without a successful renewal,
// before the server can have let anyone else in. That holds while clocks run
// at the same rate. It does not hold for a leader that stalls (a long GC or a
// frozen VM) and resumes after its key expired, which is why each lease
// carries a fencing token: the revision at which it was acquired. Tokens
// only grow, and whatever the leader writes to checks that it holds the
// newest one (see the ledger's engine fence).
package lease

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// Bucket is the key-value bucket holding one key per game.
const Bucket = "CRASH_LEADERS"

// DefaultTTL is how long a dead leader keeps its key. It bounds how long a
// game is down when its engine dies.
const DefaultTTL = 6 * time.Second

// EnsureBucket opens the leader bucket, creating it with ttl if it does not
// exist. An existing bucket keeps its TTL (every elector must agree on it),
// and electors take their timing from the bucket, not from ttl.
func EnsureBucket(ctx context.Context, js jetstream.JetStream, ttl time.Duration, replicas int) (jetstream.KeyValue, error) {
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	if replicas <= 0 {
		replicas = 1
	}
	kv, err := js.CreateKeyValue(ctx, jetstream.KeyValueConfig{
		Bucket:   Bucket,
		History:  1,
		TTL:      ttl,
		Storage:  jetstream.FileStorage,
		Replicas: replicas,
	})
	if errors.Is(err, jetstream.ErrBucketExists) {
		kv, err = js.KeyValue(ctx, Bucket)
	}
	if err != nil {
		return nil, fmt.Errorf("lease: bucket: %w", err)
	}
	return kv, nil
}

// Elector competes for one key.
type Elector struct {
	kv     jetstream.KeyValue
	key    string
	holder string
	ttl    time.Duration
	log    *slog.Logger
}

// NewElector returns an elector for key. holder names this process in the
// key's value, for operators. The TTL is read from the bucket.
func NewElector(ctx context.Context, kv jetstream.KeyValue, key, holder string, log *slog.Logger) (*Elector, error) {
	st, err := kv.Status(ctx)
	if err != nil {
		return nil, fmt.Errorf("lease: bucket status: %w", err)
	}
	if st.TTL() <= 0 {
		return nil, errors.New("lease: the bucket has no TTL, so a dead leader would hold its key forever")
	}
	if log == nil {
		log = slog.Default()
	}
	return &Elector{kv: kv, key: key, holder: holder, ttl: st.TTL(), log: log}, nil
}

// TTL is the bucket's key lifetime.
func (e *Elector) TTL() time.Duration { return e.ttl }

// Acquire waits until this elector holds the key, or ctx ends.
func (e *Elector) Acquire(ctx context.Context) (*Lease, error) {
	poll := max(e.ttl/12, 50*time.Millisecond)
	logged := false
	for {
		sent := time.Now()
		attempt, cancel := context.WithTimeout(ctx, e.ttl/4)
		rev, err := e.kv.Create(attempt, e.key, []byte(e.holder))
		cancel()
		if err == nil {
			return e.hold(rev, sent), nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !errors.Is(err, jetstream.ErrKeyExists) {
			e.log.Warn("lease: acquire failed; retrying", "key", e.key, "err", err)
		} else if !logged {
			holder := "?"
			if cur, err := e.kv.Get(ctx, e.key); err == nil {
				holder = string(cur.Value())
			}
			e.log.Info("lease: standing by", "key", e.key, "leader", holder)
			logged = true
		}
		select {
		case <-time.After(poll):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// Lease is a held key.
type Lease struct {
	e     *Elector
	token uint64
	lost  chan struct{}
	stop  chan struct{}
	done  chan struct{}

	mu       sync.Mutex
	rev      uint64
	released bool
	lostOnce sync.Once
}

func (e *Elector) hold(rev uint64, sent time.Time) *Lease {
	l := &Lease{e: e, token: rev, rev: rev, lost: make(chan struct{}), stop: make(chan struct{}), done: make(chan struct{})}
	go l.renew(sent)
	return l
}

// Token is the fencing token: the revision at which this lease was acquired.
// Every later lease on any key in the bucket has a larger one.
func (l *Lease) Token() uint64 { return l.token }

// Lost is closed when this process may no longer be the only holder: a
// renewal was refused, or none succeeded for 2/3 of the TTL. Stop work at
// once; do not finish anything.
func (l *Lease) Lost() <-chan struct{} { return l.lost }

func (l *Lease) markLost(reason string, err error) {
	l.lostOnce.Do(func() {
		l.e.log.Error("lease: lost", "key", l.e.key, "token", l.token, "reason", reason, "err", err)
		close(l.lost)
	})
}

// renew rewrites the key every TTL/4. valid is when, counting from the
// send time of the last renewal the server accepted, the leader must assume
// the key could have expired: 2/3 of TTL, leaving a third for clock drift.
func (l *Lease) renew(sent time.Time) {
	defer close(l.done)
	e := l.e
	valid := time.NewTimer(time.Until(sent.Add(e.ttl * 2 / 3)))
	defer valid.Stop()
	tick := time.NewTicker(e.ttl / 4)
	defer tick.Stop()
	for {
		select {
		case <-l.stop:
			return
		case <-valid.C:
			l.markLost("no renewal succeeded in time", nil)
			return
		case <-tick.C:
		}
		l.mu.Lock()
		rev := l.rev
		l.mu.Unlock()
		sent := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), e.ttl/4)
		next, err := e.kv.Update(ctx, e.key, []byte(e.holder), rev)
		cancel()
		switch {
		case err == nil:
			l.mu.Lock()
			l.rev = next
			l.mu.Unlock()
			valid.Reset(time.Until(sent.Add(e.ttl * 2 / 3)))
		case errors.Is(err, jetstream.ErrKeyRevisionMismatch):
			// The key moved on without us: it expired and someone else took
			// it, or it was deleted. Either way we are no longer the leader.
			l.markLost("renewal refused", err)
			return
		default:
			e.log.Warn("lease: renewal failed; retrying", "key", e.key, "err", err)
		}
	}
}

// Release stops renewing and deletes the key if this lease still holds it,
// so a standby takes over without waiting for the TTL. Call it once the
// leader's work has stopped.
func (l *Lease) Release(ctx context.Context) error {
	l.mu.Lock()
	if l.released {
		l.mu.Unlock()
		return nil
	}
	l.released = true
	l.mu.Unlock()
	close(l.stop)
	<-l.done
	select {
	case <-l.lost:
		return nil // someone else may hold it now; leave it alone
	default:
	}
	l.mu.Lock()
	rev := l.rev
	l.mu.Unlock()
	l.lostOnce.Do(func() { close(l.lost) })
	err := l.e.kv.Delete(ctx, l.e.key, jetstream.LastRevision(rev))
	if errors.Is(err, jetstream.ErrKeyRevisionMismatch) {
		return nil // already expired, or taken over
	}
	return err
}
