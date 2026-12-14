package libp2p

import (
	"container/list"
	"context"
	"encoding/binary"
	"log/slog"
	"sync"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"
)

const (
	// seqnoWindowSize is how far below a peer's highest seen seqno a message
	// may still be accepted, provided that exact seqno was not seen before.
	// It must be a multiple of 64.
	seqnoWindowSize = 4096

	// seqnoWindowMaxPeers caps the number of peers with an in-memory window.
	// Each window takes seqnoWindowSize/8 bytes plus bookkeeping.
	seqnoWindowMaxPeers = 8192
)

// seqnoWindow is the replay window of one peer.
type seqnoWindow struct {
	peer peer.ID
	// max is the highest seqno accepted from the peer. It always equals the
	// value persisted in the metadata store.
	max uint64
	// floor is the persisted seqno the window was created from. Which seqnos
	// at or below it were seen is unknown, so all of them count as seen.
	floor uint64
	// seen has one bit per seqno in (max-seqnoWindowSize, max], at index
	// seqno % seqnoWindowSize.
	seen [seqnoWindowSize / 64]uint64
}

func (w *seqnoWindow) isSeen(seqno uint64) bool {
	i := seqno % seqnoWindowSize
	return w.seen[i/64]&(1<<(i%64)) != 0
}

func (w *seqnoWindow) markSeen(seqno uint64) {
	i := seqno % seqnoWindowSize
	w.seen[i/64] |= 1 << (i % 64)
}

// advance moves the top of the window up to seqno, which must be above max,
// and forgets the seqnos that fall out of it.
func (w *seqnoWindow) advance(seqno uint64) {
	if seqno-w.max >= seqnoWindowSize {
		clear(w.seen[:])
	} else {
		// count steps instead of comparing s to seqno: s wraps at the top of uint64
		for s, n := w.max+1, seqno-w.max; n > 0; s, n = s+1, n-1 {
			i := s % seqnoWindowSize
			w.seen[i/64] &^= 1 << (i % 64)
		}
	}
	w.max = seqno
}

// windowedSeqnoValidator is a default pubsub validator that ignores replayed
// messages outside the seen cache window, like pubsub.BasicSeqnoValidator, and
// tolerates reordering of one peer's messages.
//
// BasicSeqnoValidator accepts a message only if its seqno is above the highest
// seqno seen from its author. go-libp2p-pubsub validates messages
// concurrently, both on publish and on receive, and one peer's messages can
// arrive over different mesh paths, so seqno N+1 is often validated before N,
// and N is then dropped.
//
// This validator keeps, per peer, a bitmap of the last seqnoWindowSize seqnos
// below the highest one. A seqno inside that window is accepted once; a seqno
// below the window, or seen before, is ignored. Each seqno is therefore still
// accepted at most once.
//
// Only the highest seqno per peer is persisted. After a restart, or after a
// peer's window is evicted from memory, the persisted value is the floor: no
// seqno at or below it is accepted.
type windowedSeqnoValidator struct {
	meta   pubsub.PeerMetadataStore
	logger *slog.Logger

	mu      sync.Mutex
	windows map[peer.ID]*list.Element // values are *seqnoWindow
	lru     *list.List                // most recently used first
}

func newWindowedSeqnoValidator(meta pubsub.PeerMetadataStore, logger *slog.Logger) pubsub.ValidatorEx {
	v := &windowedSeqnoValidator{
		meta:    meta,
		logger:  logger,
		windows: make(map[peer.ID]*list.Element),
		lru:     list.New(),
	}
	return v.validate
}

func (v *windowedSeqnoValidator) validate(ctx context.Context, _ peer.ID, m *pubsub.Message) pubsub.ValidationResult {
	// A message without a well-formed seqno cannot be tracked.
	seqnoBytes := m.GetSeqno()
	if len(seqnoBytes) != 8 {
		return pubsub.ValidationIgnore
	}
	seqno := binary.BigEndian.Uint64(seqnoBytes)
	p := m.GetFrom()

	v.mu.Lock()
	defer v.mu.Unlock()

	storedBytes, err := v.meta.Get(ctx, p)
	if err != nil {
		v.logger.Warn("error retrieving peer nonce", "err", err)
		return pubsub.ValidationIgnore
	}
	var stored uint64
	if len(storedBytes) == 8 {
		stored = binary.BigEndian.Uint64(storedBytes)
	}

	w := v.window(p, stored)

	switch {
	case seqno <= w.floor:
		return pubsub.ValidationIgnore
	case seqno > w.max:
		w.advance(seqno)
		w.markSeen(seqno)
		storedBytes = make([]byte, 8)
		binary.BigEndian.PutUint64(storedBytes, seqno)
		if err := v.meta.Put(ctx, p, storedBytes); err != nil {
			v.logger.Warn("error storing peer nonce", "err", err)
		}
		return pubsub.ValidationAccept
	case w.max-seqno >= seqnoWindowSize || w.isSeen(seqno):
		return pubsub.ValidationIgnore
	default:
		w.markSeen(seqno)
		return pubsub.ValidationAccept
	}
}

// window returns the peer's window, most recently used. The persisted seqno is
// the source of truth: if it differs from the window's highest seqno (the
// state was reset with `ipfs pubsub reset`, or a write failed), or the peer
// has no window, a new one is started with the persisted seqno as its floor.
func (v *windowedSeqnoValidator) window(p peer.ID, stored uint64) *seqnoWindow {
	if el, ok := v.windows[p]; ok {
		w := el.Value.(*seqnoWindow)
		if w.max == stored {
			v.lru.MoveToFront(el)
			return w
		}
		*w = seqnoWindow{peer: p, max: stored, floor: stored}
		v.lru.MoveToFront(el)
		return w
	}

	if v.lru.Len() >= seqnoWindowMaxPeers {
		oldest := v.lru.Back()
		delete(v.windows, oldest.Value.(*seqnoWindow).peer)
		v.lru.Remove(oldest)
	}
	w := &seqnoWindow{peer: p, max: stored, floor: stored}
	v.windows[p] = v.lru.PushFront(w)
	return w
}
