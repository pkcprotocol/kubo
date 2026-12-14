package libp2p

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ipfs/go-datastore"
	syncds "github.com/ipfs/go-datastore/sync"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protodelim"
)

// replayPeer is a pubsub peer that records the messages it receives on a
// topic and can send them again, unchanged, to the peers it got them from. It
// speaks the floodsub protocol, which gossipsub nodes accept.
type replayPeer struct {
	h host.Host

	mu       sync.Mutex
	out      []network.Stream
	recorded []*pb.Message
}

func newReplayPeer(h host.Host) *replayPeer {
	r := &replayPeer{h: h}
	h.SetStreamHandler(pubsub.FloodSubID, func(s network.Stream) {
		defer s.Close()
		rd := bufio.NewReader(s)
		for {
			rpc := new(pb.RPC)
			if err := protodelim.UnmarshalFrom(rd, rpc); err != nil {
				return
			}
			r.mu.Lock()
			r.recorded = append(r.recorded, rpc.GetPublish()...)
			r.mu.Unlock()
		}
	})
	return r
}

// subscribe opens a pubsub stream to p and subscribes to the topic.
func (r *replayPeer) subscribe(ctx context.Context, t *testing.T, p peer.ID, topic string) {
	t.Helper()
	s, err := r.h.NewStream(ctx, p, pubsub.FloodSubID)
	require.NoError(t, err)
	subscribe := true
	_, err = protodelim.MarshalTo(s, &pb.RPC{Subscriptions: []*pb.RPC_SubOpts{{Subscribe: &subscribe, Topicid: &topic}}})
	require.NoError(t, err)
	r.mu.Lock()
	r.out = append(r.out, s)
	r.mu.Unlock()
}

// replay sends every recorded message to every peer and returns how many
// messages were recorded.
func (r *replayPeer) replay(t *testing.T) int {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.out {
		_, err := protodelim.MarshalTo(s, &pb.RPC{Publish: r.recorded})
		require.NoError(t, err)
	}
	return len(r.recorded)
}

// TestSeqnoValidatorStopsReplayAfterSeenCacheExpiry covers the scenario the
// seqno validator exists for (https://github.com/ipfs/kubo/issues/9665): a
// message that comes back to a mesh after the seen-messages cache
// (Pubsub.SeenMessagesTTL) has forgotten it must not be delivered or
// propagated again.
//
// Five gossipsub nodes in a ring publish and receive messages. A sixth peer
// records them, waits until every seen cache has expired, and sends them
// again. The control case without a seqno validator shows that the seen cache
// alone lets the replays through.
func TestSeqnoValidatorStopsReplayAfterSeenCacheExpiry(t *testing.T) {
	const (
		topic       = "replay-test"
		nodeCount   = 5
		perNode     = 4 // messages published by each node, concurrently
		seenTTL     = time.Second
		sweepPeriod = time.Minute // go-libp2p-pubsub drops expired seen-cache entries once a minute
	)

	// run returns, per node, how often each message was delivered to its subscriber.
	run := func(t *testing.T, validator func() pubsub.ValidatorEx) []map[string]int {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		mn := mocknet.New()
		defer mn.Close()
		hosts := make([]host.Host, nodeCount+1)
		for i := range hosts {
			h, err := mn.GenPeer()
			require.NoError(t, err)
			hosts[i] = h
		}
		require.NoError(t, mn.LinkAll())

		var mu sync.Mutex
		delivered := make([]map[string]int, nodeCount)
		topics := make([]*pubsub.Topic, nodeCount)
		for i := range nodeCount {
			opts := []pubsub.Option{pubsub.WithSeenMessagesTTL(seenTTL), pubsub.WithFloodPublish(true)}
			if validator != nil {
				opts = append(opts, pubsub.WithDefaultValidator(validator()))
			}
			ps, err := pubsub.NewGossipSub(ctx, hosts[i], opts...)
			require.NoError(t, err)
			topics[i], err = ps.Join(topic)
			require.NoError(t, err)
			sub, err := topics[i].Subscribe()
			require.NoError(t, err)

			delivered[i] = make(map[string]int)
			go func() {
				for {
					msg, err := sub.Next(ctx)
					if err != nil {
						return
					}
					mu.Lock()
					delivered[i][string(msg.Data)]++
					mu.Unlock()
				}
			}()
		}

		// a ring, so every message reaches every node over two paths
		for i := range nodeCount {
			_, err := mn.ConnectPeers(hosts[i].ID(), hosts[(i+1)%nodeCount].ID())
			require.NoError(t, err)
		}
		replayer := newReplayPeer(hosts[nodeCount])
		for _, i := range []int{0, 2} {
			_, err := mn.ConnectPeers(replayer.h.ID(), hosts[i].ID())
			require.NoError(t, err)
			replayer.subscribe(ctx, t, hosts[i].ID(), topic)
		}
		time.Sleep(5 * time.Second) // let the mesh form

		var wg sync.WaitGroup
		for i := range nodeCount {
			for m := range perNode {
				wg.Go(func() {
					require.NoError(t, topics[i].Publish(ctx, fmt.Appendf(nil, "node %d message %d", i, m)))
				})
			}
		}
		wg.Wait()
		time.Sleep(5 * time.Second)

		mu.Lock()
		for i, got := range delivered {
			require.Len(t, got, nodeCount*perNode, "node %d did not receive every message", i)
			for data, n := range got {
				require.Equal(t, 1, n, "node %d received %q more than once before the replay", i, data)
			}
		}
		mu.Unlock()

		// wait until every node's seen cache has forgotten the messages
		time.Sleep(seenTTL + 2*sweepPeriod)
		require.GreaterOrEqual(t, replayer.replay(t), nodeCount*perNode)
		time.Sleep(10 * time.Second)

		cancel()
		for _, h := range hosts {
			require.NoError(t, h.Close())
		}
		synctest.Wait()
		return delivered
	}

	logger := slog.New(slog.DiscardHandler)

	t.Run("windowed seqno validator", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			delivered := run(t, func() pubsub.ValidatorEx {
				return newWindowedSeqnoValidator(&seqnoStore{ds: syncds.MutexWrap(datastore.NewMapDatastore())}, logger)
			})
			for i, got := range delivered {
				for data, n := range got {
					require.Equal(t, 1, n, "node %d received %q again after the replay", i, data)
				}
			}
		})
	})

	// Without the validator the replayed messages are delivered again, which
	// shows that the case above passes because of the validator.
	t.Run("control: no seqno validator", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			delivered := run(t, nil)
			for i, got := range delivered {
				for data, n := range got {
					// a node drops incoming messages that claim to be its own
					if strings.HasPrefix(data, fmt.Sprintf("node %d ", i)) {
						continue
					}
					require.Greater(t, n, 1, "node %d did not receive the replay of %q", i, data)
				}
			}
		})
	})
}
