package helpers

import (
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"

	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/converter"
	"google.golang.org/protobuf/proto"
)

// TestStorageDriverPlugin is a minimal Endure plugin that provides an in-memory external storage driver.
type TestStorageDriverPlugin struct {
	driver *memoryStorageDriver
}

func NewTestStorageDriverPlugin() *TestStorageDriverPlugin {
	return &TestStorageDriverPlugin{
		driver: &memoryStorageDriver{
			objects: make(map[string][]byte),
		},
	}
}

func (p *TestStorageDriverPlugin) Init() error {
	return nil
}

func (p *TestStorageDriverPlugin) Name() string {
	return "test-memory"
}

func (p *TestStorageDriverPlugin) StorageDriver() converter.StorageDriver {
	return p.driver
}

func (p *TestStorageDriverPlugin) ObjectCount() int {
	return p.driver.objectCount()
}

type memoryStorageDriver struct {
	mu      sync.Mutex
	seq     atomic.Uint64
	objects map[string][]byte
}

func (d *memoryStorageDriver) Name() string {
	return "test.memory"
}

func (d *memoryStorageDriver) Type() string {
	return "test.memory"
}

func (d *memoryStorageDriver) Store(ctx converter.StorageDriverStoreContext, payloads []*commonpb.Payload) ([]converter.StorageDriverClaim, error) {
	claims := make([]converter.StorageDriverClaim, len(payloads))
	limiter := ctx.GetLimiter()

	for i, p := range payloads {
		if err := limiter.Permit(ctx.Context, p, func() error {
			data, err := proto.Marshal(p)
			if err != nil {
				return err
			}
			key := strconv.FormatUint(d.seq.Add(1), 10)
			d.mu.Lock()
			d.objects[key] = data
			d.mu.Unlock()
			claims[i] = converter.StorageDriverClaim{
				ClaimData: map[string]string{"key": key},
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}

	return claims, nil
}

func (d *memoryStorageDriver) Retrieve(ctx converter.StorageDriverRetrieveContext, claims []converter.StorageDriverClaim) ([]*commonpb.Payload, error) {
	out := make([]*commonpb.Payload, len(claims))
	limiter := ctx.GetLimiter()

	for i, claim := range claims {
		if err := limiter.Permit(ctx.Context, claim, func() error {
			key := claim.ClaimData["key"]
			d.mu.Lock()
			data, ok := d.objects[key]
			d.mu.Unlock()
			if !ok {
				return fmt.Errorf("memory storage object %q not found", key)
			}
			p := &commonpb.Payload{}
			if err := proto.Unmarshal(data, p); err != nil {
				return err
			}
			out[i] = p
			return nil
		}); err != nil {
			return nil, err
		}
	}

	return out, nil
}

func (d *memoryStorageDriver) objectCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.objects)
}
