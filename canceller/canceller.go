package canceller

import (
	"errors"
	"sync"
)

type Cancellable func() error

type Canceller struct {
	ids sync.Map
}

func (c *Canceller) Register(id uint64, cancel Cancellable) {
	if cancel == nil {
		return
	}

	c.ids.Store(id, cancel)
}

func (c *Canceller) Discard(id uint64) {
	c.ids.Delete(id)
}

// Cancel invokes all registered cancellers for ids and joins every returned error.
func (c *Canceller) Cancel(ids ...uint64) error {
	var errs []error
	for _, id := range ids {
		cancel, ok := c.ids.LoadAndDelete(id)
		if !ok {
			continue
		}

		if err := cancel.(Cancellable)(); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}
