package queue

import (
	"slices"
	"sync"

	"github.com/temporalio/roadrunner-temporal/v6/internal"
	"go.temporal.io/api/common/v1"
	"go.temporal.io/api/failure/v1"
)

type MessageQueue struct {
	SeqID func() uint64
	mu    sync.Mutex
	queue []*internal.Message
}

func NewMessageQueue(seqID func() uint64) *MessageQueue {
	return &MessageQueue{
		SeqID: seqID,
		queue: make([]*internal.Message, 0, 5),
	}
}

func (mq *MessageQueue) Flush() {
	mq.mu.Lock()
	clear(mq.queue)
	mq.queue = mq.queue[0:0]
	mq.mu.Unlock()
}

// AllocateMessage populates ret with a new sequence ID and command metadata.
func (mq *MessageQueue) AllocateMessage(cmd any, payloads *common.Payloads, header *common.Header, ret *internal.Message, wfPid int) {
	ret.ID = mq.SeqID()
	ret.Command = cmd
	ret.WorkflowWorkerPID = wfPid
	ret.Payloads = payloads
	ret.Header = header
}

func (mq *MessageQueue) PushCommand(cmd any, payloads *common.Payloads, header *common.Header, wfPid int) {
	mq.mu.Lock()
	mq.queue = append(mq.queue, &internal.Message{
		ID:                mq.SeqID(),
		WorkflowWorkerPID: wfPid,
		Command:           cmd,
		Payloads:          payloads,
		Header:            header,
	})
	mq.mu.Unlock()
}

func (mq *MessageQueue) PushResponse(id uint64, payloads *common.Payloads, wfPid int) {
	mq.mu.Lock()
	mq.queue = append(mq.queue, &internal.Message{
		ID:                id,
		WorkflowWorkerPID: wfPid,
		Payloads:          payloads,
	})
	mq.mu.Unlock()
}

func (mq *MessageQueue) PushError(id uint64, failure *failure.Failure, wfPid int) {
	mq.mu.Lock()
	mq.queue = append(mq.queue, &internal.Message{
		ID:                id,
		WorkflowWorkerPID: wfPid,
		Failure:           failure,
	})
	mq.mu.Unlock()
}

// Messages returns a snapshot copy of the queued messages.
func (mq *MessageQueue) Messages() []*internal.Message {
	mq.mu.Lock()
	defer mq.mu.Unlock()
	return slices.Clone(mq.queue)
}
