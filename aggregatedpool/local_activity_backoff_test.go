package aggregatedpool

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.temporal.io/api/sdk/v1"
	bindings "go.temporal.io/sdk/internalbindings"
	"go.temporal.io/sdk/workflow"
)

type backoffStubEnv struct {
	bindings.WorkflowEnvironment
	duration      time.Duration
	fireTimer     bindings.ResultHandler
	params        bindings.ExecuteLocalActivityParams
	canceledTimer *bindings.TimerID
}

func (e *backoffStubEnv) NewTimer(d time.Duration, _ workflow.TimerOptions, _ []*sdk.EventGroupMarker, handler bindings.ResultHandler) *bindings.TimerID {
	e.duration = d
	e.fireTimer = handler
	return &bindings.TimerID{}
}

func (e *backoffStubEnv) ExecuteLocalActivity(params bindings.ExecuteLocalActivityParams, _ bindings.LocalActivityResultHandler) bindings.LocalActivityID {
	e.params = params
	return bindings.LocalActivityID{}
}

func (e *backoffStubEnv) RequestCancelTimer(id bindings.TimerID) {
	e.canceledTimer = &id
}

func localActivityBackoff() (*Workflow, *backoffStubEnv) {
	env := &backoffStubEnv{}
	wp := newCancelTestWorkflow(env)
	wp.inLoop = 1
	callback := wp.createLocalActivityCallback(42, bindings.ExecuteLocalActivityParams{Attempt: 1})
	callback(&bindings.LocalActivityResultWrapper{
		Err: errors.New("failed"), Attempt: 1, Backoff: 30 * time.Second,
	})
	return wp, env
}

func TestLocalActivityBackoffStartsTimer(t *testing.T) {
	_, env := localActivityBackoff()
	require.Equal(t, 30*time.Second, env.duration)
}

func TestLocalActivityBackoffRetriesAfterTimer(t *testing.T) {
	wp, env := localActivityBackoff()
	require.NotNil(t, env.fireTimer)
	env.fireTimer(nil, nil)
	for _, callback := range wp.callbacks {
		callback()
	}
	require.Equal(t, int32(2), env.params.Attempt)
}

func TestLocalActivityBackoffCancelsTimer(t *testing.T) {
	wp, env := localActivityBackoff()
	require.NoError(t, wp.canceller.Cancel(42))
	require.Equal(t, &bindings.TimerID{}, env.canceledTimer)
}
