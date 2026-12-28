package registry

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRegistry_PushBeforeListen(t *testing.T) {
	var reg Registry[string]
	wantErr := errors.New("start failed")
	reg.Push(1, "tok", wantErr)

	var gotVal string
	var gotErr error
	var calls int
	reg.Listen(1, func(val string, err error) {
		calls++
		gotVal = val
		gotErr = err
	})

	require.Equal(t, 1, calls)
	require.Equal(t, "tok", gotVal)
	require.ErrorIs(t, gotErr, wantErr)
}

func TestRegistry_ListenBeforePush(t *testing.T) {
	var reg Registry[string]

	var gotVal string
	var gotErr error
	var calls int
	reg.Listen(2, func(val string, err error) {
		calls++
		gotVal = val
		gotErr = err
	})
	require.Equal(t, 0, calls)

	reg.Push(2, "async-token", nil)
	require.Equal(t, 1, calls)
	require.Equal(t, "async-token", gotVal)
	require.NoError(t, gotErr)
}

func TestRegistry_DiscardInsideCallbackDoesNotDeadlock(t *testing.T) {
	var reg Registry[string]
	reg.Push(3, "tok", nil)

	var calls int
	reg.Listen(3, func(val string, err error) {
		calls++
		reg.Discard(3)
		require.Equal(t, "tok", val)
		require.NoError(t, err)
	})
	require.Equal(t, 1, calls)

	// Entry was discarded, so a later Listen must not run immediately.
	var secondCalls int
	reg.Listen(3, func(string, error) {
		secondCalls++
	})
	require.Equal(t, 0, secondCalls)
}

func TestRegistry_ConcurrentListenPushDeliversExactlyOnce(t *testing.T) {
	var reg Registry[uint64]

	for id := range uint64(500) {
		var calls atomic.Int32
		var wg sync.WaitGroup
		start := make(chan struct{})

		wg.Go(func() {
			<-start
			reg.Listen(id, func(val uint64, err error) {
				calls.Add(1)
				assert.Equal(t, id, val)
				assert.NoError(t, err)
				reg.Discard(id)
			})
		})

		wg.Go(func() {
			<-start
			reg.Push(id, id, nil)
		})

		close(start)
		wg.Wait()

		require.Equal(t, int32(1), calls.Load(), "id %d must deliver exactly once", id)
	}
}
