package libp2p

import (
	"encoding/binary"
	"log/slog"
	"math"
	"math/rand/v2"
	"sync"
	"testing"

	"github.com/ipfs/go-datastore"
	syncds "github.com/ipfs/go-datastore/sync"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/test"
	"github.com/stretchr/testify/require"
)

func seqnoMessage(from peer.ID, seqno uint64) *pubsub.Message {
	b := make([]byte, 8)
	binary.BigEndian.PutUint64(b, seqno)
	return &pubsub.Message{Message: &pb.Message{From: []byte(from), Seqno: b}}
}

func TestWindowedSeqnoValidator(t *testing.T) {
	ctx := t.Context()
	logger := slog.New(slog.DiscardHandler)

	newPeer := func(t *testing.T) peer.ID {
		t.Helper()
		p, err := test.RandPeerID()
		require.NoError(t, err)
		return p
	}
	// newValidatorOn returns a validator on store, like the one of a node that just started.
	newValidatorOn := func(store *SeqnoStore) func(peer.ID, uint64) pubsub.ValidationResult {
		validate := newWindowedSeqnoValidator(store, logger)
		return func(p peer.ID, seqno uint64) pubsub.ValidationResult {
			return validate(ctx, p, seqnoMessage(p, seqno))
		}
	}
	newValidator := func(ds datastore.Datastore) func(peer.ID, uint64) pubsub.ValidationResult {
		return newValidatorOn(NewSeqnoStore(ds))
	}
	newDatastore := func() datastore.Datastore {
		return syncds.MutexWrap(datastore.NewMapDatastore())
	}
	// a go-libp2p-pubsub publisher starts its seqno counter at the wall clock in nanoseconds
	const base = uint64(1_700_000_000_000_000_000)

	t.Run("accepts increasing seqnos", func(t *testing.T) {
		validate := newValidator(newDatastore())
		p := newPeer(t)
		for i := range uint64(10) {
			require.Equal(t, pubsub.ValidationAccept, validate(p, base+i))
		}
	})

	// The regression: seqno N+1 validated before N must not cause N to be dropped.
	t.Run("accepts reordered seqnos inside the window", func(t *testing.T) {
		validate := newValidator(newDatastore())
		p := newPeer(t)
		require.Equal(t, pubsub.ValidationAccept, validate(p, base+1))
		require.Equal(t, pubsub.ValidationAccept, validate(p, base))

		require.Equal(t, pubsub.ValidationAccept, validate(p, base+seqnoWindowSize))
		require.Equal(t, pubsub.ValidationAccept, validate(p, base+2), "lowest seqno still inside the window")
	})

	t.Run("ignores a replayed seqno inside the window", func(t *testing.T) {
		validate := newValidator(newDatastore())
		p := newPeer(t)
		require.Equal(t, pubsub.ValidationAccept, validate(p, base))
		require.Equal(t, pubsub.ValidationAccept, validate(p, base+5))
		require.Equal(t, pubsub.ValidationAccept, validate(p, base+3))

		require.Equal(t, pubsub.ValidationIgnore, validate(p, base), "replay of a seqno accepted as a new maximum")
		require.Equal(t, pubsub.ValidationIgnore, validate(p, base+5), "replay of the current maximum")
		require.Equal(t, pubsub.ValidationIgnore, validate(p, base+3), "replay of a seqno accepted out of order")
	})

	t.Run("ignores a seqno below the window", func(t *testing.T) {
		validate := newValidator(newDatastore())
		p := newPeer(t)
		require.Equal(t, pubsub.ValidationAccept, validate(p, base))
		require.Equal(t, pubsub.ValidationAccept, validate(p, base+seqnoWindowSize+1))

		require.Equal(t, pubsub.ValidationIgnore, validate(p, base), "replayed and below the window")
		require.Equal(t, pubsub.ValidationIgnore, validate(p, base+1), "never seen, but below the window")
	})

	// Seqnos that slid out of the window share bitmap slots with newer ones;
	// a stale bit must not make a new seqno look seen.
	t.Run("forgets seqnos that slide out of the window", func(t *testing.T) {
		validate := newValidator(newDatastore())
		p := newPeer(t)
		require.Equal(t, pubsub.ValidationAccept, validate(p, base))
		require.Equal(t, pubsub.ValidationAccept, validate(p, base+seqnoWindowSize+10))
		require.Equal(t, pubsub.ValidationAccept, validate(p, base+seqnoWindowSize), "same bitmap slot as base")
		require.Equal(t, pubsub.ValidationIgnore, validate(p, base+seqnoWindowSize))
	})

	t.Run("each seqno is accepted exactly once in any order", func(t *testing.T) {
		validate := newValidator(newDatastore())
		p := newPeer(t)
		// shuffle within blocks far smaller than the window, as concurrent validation does
		const n, block = 20_000, 64
		seqnos := make([]uint64, n)
		for i := range seqnos {
			seqnos[i] = base + uint64(i)
		}
		for i := 0; i < n; i += block {
			b := seqnos[i:min(i+block, n)]
			rand.Shuffle(len(b), func(x, y int) { b[x], b[y] = b[y], b[x] })
		}
		for _, s := range seqnos {
			require.Equal(t, pubsub.ValidationAccept, validate(p, s))
		}
		for _, s := range seqnos {
			require.Equal(t, pubsub.ValidationIgnore, validate(p, s))
		}
	})

	t.Run("concurrent validation accepts each seqno exactly once", func(t *testing.T) {
		validate := newValidator(newDatastore())
		p := newPeer(t)
		const n = 1000 // below the window size, so no seqno can fall out of it
		results := make([][2]pubsub.ValidationResult, n)
		var wg sync.WaitGroup
		for i := range n {
			for attempt := range 2 {
				wg.Go(func() { results[i][attempt] = validate(p, base+uint64(i)) })
			}
		}
		wg.Wait()
		for i, r := range results {
			require.ElementsMatch(t, []pubsub.ValidationResult{pubsub.ValidationAccept, pubsub.ValidationIgnore}, r[:], "seqno %d", i)
		}
	})

	t.Run("isolates peers", func(t *testing.T) {
		validate := newValidator(newDatastore())
		a, b := newPeer(t), newPeer(t)
		require.Equal(t, pubsub.ValidationAccept, validate(a, base+100))
		require.Equal(t, pubsub.ValidationAccept, validate(b, base))
		require.Equal(t, pubsub.ValidationIgnore, validate(b, base))
	})

	t.Run("persists only the highest seqno", func(t *testing.T) {
		ds := newDatastore()
		store := NewSeqnoStore(ds)
		validate := newValidatorOn(store)
		p := newPeer(t)
		require.Equal(t, pubsub.ValidationAccept, validate(p, base+5))
		require.Equal(t, pubsub.ValidationAccept, validate(p, base+2))
		require.NoError(t, store.Close(ctx))

		val, err := ds.Get(ctx, datastore.NewKey(SeqnoStorePrefix+p.String()))
		require.NoError(t, err)
		require.Equal(t, base+5, binary.BigEndian.Uint64(val))
	})

	// After a restart the bitmap is gone, so nothing at or below the
	// persisted seqno may be accepted, seen before or not.
	t.Run("persisted seqno is the floor after a restart", func(t *testing.T) {
		ds := newDatastore()
		store := NewSeqnoStore(ds)
		validate := newValidatorOn(store)
		p := newPeer(t)
		require.Equal(t, pubsub.ValidationAccept, validate(p, base+5))
		require.Equal(t, pubsub.ValidationAccept, validate(p, base+3))
		require.NoError(t, store.Close(ctx))

		validate = newValidator(ds)
		require.Equal(t, pubsub.ValidationIgnore, validate(p, base+5))
		require.Equal(t, pubsub.ValidationIgnore, validate(p, base+3))
		require.Equal(t, pubsub.ValidationIgnore, validate(p, base+4), "never seen, but below the floor")

		require.Equal(t, pubsub.ValidationAccept, validate(p, base+7))
		require.Equal(t, pubsub.ValidationAccept, validate(p, base+6), "reordering above the floor")
	})

	t.Run("evicted peer falls back to its persisted seqno", func(t *testing.T) {
		validate := newValidator(newDatastore())
		p := newPeer(t)
		require.Equal(t, pubsub.ValidationAccept, validate(p, base+5))
		for range seqnoWindowMaxPeers {
			require.Equal(t, pubsub.ValidationAccept, validate(newPeer(t), base))
		}
		require.Equal(t, pubsub.ValidationIgnore, validate(p, base+5))
		require.Equal(t, pubsub.ValidationIgnore, validate(p, base+4))
		require.Equal(t, pubsub.ValidationAccept, validate(p, base+6))
	})

	// `ipfs pubsub reset` resets the store while the daemon runs.
	t.Run("resetting the store resets the peer", func(t *testing.T) {
		store := NewSeqnoStore(newDatastore())
		validate := newValidatorOn(store)
		p, other := newPeer(t), newPeer(t)
		require.Equal(t, pubsub.ValidationAccept, validate(p, math.MaxUint64-1))
		require.Equal(t, pubsub.ValidationAccept, validate(other, base))
		require.Equal(t, pubsub.ValidationIgnore, validate(p, base))

		deleted, err := store.Reset(ctx, p)
		require.NoError(t, err)
		require.EqualValues(t, 1, deleted)
		require.Equal(t, pubsub.ValidationAccept, validate(p, base))
		require.Equal(t, pubsub.ValidationIgnore, validate(other, base), "the other peer was not reset")
	})

	t.Run("handles the top of the seqno range", func(t *testing.T) {
		validate := newValidator(newDatastore())
		p := newPeer(t)
		require.Equal(t, pubsub.ValidationAccept, validate(p, math.MaxUint64-2))
		require.Equal(t, pubsub.ValidationAccept, validate(p, math.MaxUint64))
		require.Equal(t, pubsub.ValidationAccept, validate(p, math.MaxUint64-1))
		require.Equal(t, pubsub.ValidationIgnore, validate(p, math.MaxUint64))
	})

	t.Run("ignores a message without a valid seqno", func(t *testing.T) {
		validate := newWindowedSeqnoValidator(NewSeqnoStore(newDatastore()), logger)
		p := newPeer(t)
		for _, seqno := range [][]byte{nil, {}, {1, 2, 3}, make([]byte, 9)} {
			m := &pubsub.Message{Message: &pb.Message{From: []byte(p), Seqno: seqno}}
			require.Equal(t, pubsub.ValidationIgnore, validate(ctx, p, m))
		}
		require.Equal(t, pubsub.ValidationIgnore, validate(ctx, p, seqnoMessage(p, 0)), "seqno 0 is the initial floor")
	})
}
