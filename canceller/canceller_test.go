package canceller

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_CancellerNoListeners(t *testing.T) {
	c := &Canceller{}

	assert.NoError(t, c.Cancel(1))
}

func Test_CancellerListenerError(t *testing.T) {
	c := &Canceller{}
	c.Register(1, func() error {
		return errors.New("failed")
	})

	assert.Error(t, c.Cancel(1))
}

func Test_CancellerListenerDiscarded(t *testing.T) {
	c := &Canceller{}
	c.Register(1, func() error {
		return errors.New("failed")
	})

	c.Discard(1)
	assert.NoError(t, c.Cancel(1))
}

func TestCanceller_CancelsAllAndJoinsErrors(t *testing.T) {
	c := &Canceller{}
	err1 := errors.New("cancel 1 failed")
	err3 := errors.New("cancel 3 failed")
	var called []uint64

	c.Register(1, func() error {
		called = append(called, 1)
		return err1
	})
	c.Register(2, func() error {
		called = append(called, 2)
		return nil
	})
	c.Register(3, func() error {
		called = append(called, 3)
		return err3
	})
	c.Register(4, nil)

	err := c.Cancel(1, 2, 3, 4)
	require.Equal(t, []uint64{1, 2, 3}, called)
	require.ErrorIs(t, err, err1)
	require.ErrorIs(t, err, err3)
}
