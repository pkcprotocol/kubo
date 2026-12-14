package test

import (
	"testing"

	"github.com/ipfs/boxo/files"
	ipld "github.com/ipfs/go-ipld-format"
	"github.com/ipfs/kubo/core/coreapi"
	coreiface "github.com/ipfs/kubo/core/coreiface"
	"github.com/ipfs/kubo/core/coreiface/options"
	coremock "github.com/ipfs/kubo/core/mock"
	"github.com/stretchr/testify/require"
)

// TestPinLsAllMissingBlockOfPinnedDAG checks that listing all pins reports an
// error, rather than silently skipping, when a DAG that is still recursively
// pinned has lost one of its blocks.
func TestPinLsAllMissingBlockOfPinnedDAG(t *testing.T) {
	ctx := t.Context()

	node, err := coremock.NewMockNode()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, node.Close()) })
	api, err := coreapi.NewCoreAPI(node)
	require.NoError(t, err)

	dir := files.NewMapDirectory(map[string]files.Node{
		"sub": files.NewMapDirectory(map[string]files.Node{
			"file": files.NewBytesFile([]byte("content")),
		}),
	})
	root, err := api.Unixfs().Add(ctx, dir, options.Unixfs.Pin(true, ""), options.Unixfs.CidVersion(1))
	require.NoError(t, err)

	rootNode, err := api.Dag().Get(ctx, root.RootCid())
	require.NoError(t, err)
	require.Len(t, rootNode.Links(), 1)
	child := rootNode.Links()[0].Cid

	// The child is a directory node, which the walk has to read to find its
	// links. Bypass the API, which refuses to remove a pinned block.
	require.NoError(t, node.Blockstore.DeleteBlock(ctx, child))

	pins := make(chan coreiface.Pin)
	lsErr := make(chan error, 1)
	go func() {
		lsErr <- api.Pin().Ls(ctx, pins, options.Pin.Ls.All())
	}()
	for range pins {
	}
	err = <-lsErr
	require.Error(t, err)
	require.True(t, ipld.IsNotFound(err), "want a not-found error, got: %v", err)
	require.ErrorContains(t, err, root.RootCid().String())
}
