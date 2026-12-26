package registry

import (
	"sync"

	bindings "go.temporal.io/sdk/internalbindings"
)

// Registry stores one (value, err) entry and one listener per uint64 ID.
// Push delivers to a registered listener.
// Listen runs immediately if a value already exists for the ID, or waits for the next Push.
type Registry[T any] struct {
	sync.Mutex
	ids       map[uint64]entry[T]
	listeners map[uint64]ListenerFunc[T]
}

// ListenerFunc handles one (value, err) result for an ID.
type ListenerFunc[T any] func(value T, err error)

type entry[T any] struct {
	value T
	err   error
}

// Listen registers cl for id, or invokes cl immediately if Push already stored an entry for id.
func (c *Registry[T]) Listen(id uint64, cl ListenerFunc[T]) {
	if cl == nil {
		return
	}

	c.Lock()
	if e, exist := c.ids[id]; exist {
		c.Unlock()
		cl(e.value, e.err)
		return
	}

	if c.listeners == nil {
		c.listeners = make(map[uint64]ListenerFunc[T])
	}
	c.listeners[id] = cl
	c.Unlock()
}

// Push stores (value, err) for id and invokes a registered listener outside the lock.
func (c *Registry[T]) Push(id uint64, value T, err error) {
	c.Lock()
	if c.ids == nil {
		c.ids = make(map[uint64]entry[T])
	}
	c.ids[id] = entry[T]{value: value, err: err}

	listener, exist := c.listeners[id]
	if exist {
		delete(c.listeners, id)
	}
	c.Unlock()

	if exist {
		listener(value, err)
	}
}

// Discard deletes any stored entry and listener for id.
// Callers invoke Discard when the ID is no longer needed to bound memory use.
func (c *Registry[T]) Discard(id uint64) {
	c.Lock()
	delete(c.ids, id)
	delete(c.listeners, id)
	c.Unlock()
}

// IDRegistry stores child workflow execution IDs until listeners consume them.
type IDRegistry = Registry[bindings.WorkflowExecution]

// Listener is the callback type for IDRegistry.
type Listener = ListenerFunc[bindings.WorkflowExecution]

// NexusStartedRegistry maps an ExecuteNexusOperation message ID to its start token or error.
// Async starts store a non-empty token; sync starts store an empty token.
type NexusStartedRegistry = Registry[string]
