package queue

import (
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/temporalio/roadrunner-temporal/v6/internal"
	commonpb "go.temporal.io/api/common/v1"
	failurepb "go.temporal.io/api/failure/v1"
)

func TestMessageQueue_FlushError(t *testing.T) {
	var index atomic.Uint64
	mq := NewMessageQueue(func() uint64 {
		return index.Add(1)
	})

	f := &failurepb.Failure{Message: "boom"}
	mq.PushError(7, f, 42)
	msgs := mq.Messages()
	require.Len(t, msgs, 1)
	require.Equal(t, uint64(7), msgs[0].ID)
	require.Equal(t, 42, msgs[0].WorkflowWorkerPID)
	require.Same(t, f, msgs[0].Failure)

	mq.Flush()
	require.Empty(t, mq.Messages())
	require.Equal(t, uint64(0), index.Load())
}

func TestMessageQueue_FlushResponse(t *testing.T) {
	var index atomic.Uint64
	mq := NewMessageQueue(func() uint64 {
		return index.Add(1)
	})

	pls := &commonpb.Payloads{}
	mq.PushResponse(9, pls, 11)
	msgs := mq.Messages()
	require.Len(t, msgs, 1)
	require.Equal(t, uint64(9), msgs[0].ID)
	require.Equal(t, 11, msgs[0].WorkflowWorkerPID)
	require.Same(t, pls, msgs[0].Payloads)

	mq.Flush()
	require.Empty(t, mq.Messages())
	require.Equal(t, uint64(0), index.Load())
}

func TestMessageQueue_CommandIDAndAllocate(t *testing.T) {
	var index atomic.Uint64
	mq := NewMessageQueue(func() uint64 {
		return index.Add(1)
	})

	pls := &commonpb.Payloads{}
	hdr := &commonpb.Header{}
	mq.PushCommand(internal.StartWorkflow{}, pls, hdr, 99)
	msgs := mq.Messages()
	require.Len(t, msgs, 1)
	require.Equal(t, uint64(1), msgs[0].ID)
	require.Equal(t, 99, msgs[0].WorkflowWorkerPID)
	require.Equal(t, internal.StartWorkflow{}, msgs[0].Command)
	require.Same(t, pls, msgs[0].Payloads)
	require.Same(t, hdr, msgs[0].Header)

	var allocated internal.Message
	mq.AllocateMessage(internal.GetStackTrace{RunID: "r1"}, pls, hdr, &allocated, 100)
	require.Equal(t, uint64(2), allocated.ID)
	require.Equal(t, 100, allocated.WorkflowWorkerPID)
	require.Equal(t, internal.GetStackTrace{RunID: "r1"}, allocated.Command)

	mq.Flush()
	require.Empty(t, mq.Messages())
}

func TestMessageQueue_MessagesReturnsSnapshot(t *testing.T) {
	var index atomic.Uint64
	mq := NewMessageQueue(func() uint64 {
		return index.Add(1)
	})

	mq.PushCommand(internal.StartWorkflow{}, nil, nil, 1)
	snapshot := mq.Messages()
	require.Len(t, snapshot, 1)
	require.NotNil(t, snapshot[0])

	mq.Flush()
	// Flushing the queue must not clear or mutate a previously returned snapshot.
	require.NotNil(t, snapshot[0])
	require.Equal(t, uint64(1), snapshot[0].ID)
}
