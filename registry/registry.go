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
	ids       sync.Map
	listeners sync.Map
}

// ListenerFunc handles one (value, err) result for an ID.
type ListenerFunc[T any] func(value T, err error)

type entry[T any] struct {
	value T
	err   error
}

func (c *Registry[T]) Listen(id uint64, cl ListenerFunc[T]) {
	c.listeners.Store(id, cl)
	val, exist := c.ids.Load(id)
	if exist {
		c.Lock()
		e := val.(entry[T])
		cl(e.value, e.err)
		c.Unlock()
	}
}

func (c *Registry[T]) Push(id uint64, value T, err error) {
	c.ids.Store(id, entry[T]{value: value, err: err})
	l, exist := c.listeners.Load(id)
	if exist {
		c.Lock()
		list := l.(ListenerFunc[T])
		list(value, err)
		c.Unlock()
	}
}

// Discard deletes any stored entry and listener for id.
// Callers invoke Discard when the ID is no longer needed to bound memory use.
func (c *Registry[T]) Discard(id uint64) {
	c.ids.Delete(id)
	c.listeners.Delete(id)
}

// IDRegistry stores child workflow execution IDs until listeners consume them.
type IDRegistry = Registry[bindings.WorkflowExecution]

// Listener is the callback type for IDRegistry.
type Listener = ListenerFunc[bindings.WorkflowExecution]

// NexusStartedRegistry maps an ExecuteNexusOperation message ID to its start token or error.
// Async starts store a non-empty token; sync starts store an empty token.
type NexusStartedRegistry = Registry[string]
