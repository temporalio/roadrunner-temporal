package dataconverter

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/workflow"
)

func TestPassthroughAndCloning(t *testing.T) {
	dc := NewDataConverter(converter.GetDefaultDataConverter())

	orig, err := dc.ToPayloads("tests")
	require.NoError(t, err)
	require.Len(t, orig.Payloads, 1)

	// Give the backing slice extra capacity to verify aliasing does not occur.
	full := make([]*commonpb.Payload, 4)
	full[0] = orig.Payloads[0]
	input := &commonpb.Payloads{Payloads: full[:1]}

	var out *commonpb.Payloads
	require.NoError(t, dc.FromPayloads(input, &out))
	require.Len(t, out.Payloads, 1)

	extra, err := dc.ToPayload("extra")
	require.NoError(t, err)
	out.Payloads = append(out.Payloads, extra)

	// Mutating out.Payloads must not modify input's backing array.
	require.Nil(t, full[1])
}

func TestFromPayloads_EdgeCases(t *testing.T) {
	dc := NewDataConverter(converter.GetDefaultDataConverter())

	t.Run("nil payloads leaves target unchanged", func(t *testing.T) {
		var out *commonpb.Payloads
		require.NoError(t, dc.FromPayloads(nil, &out))
		require.Nil(t, out)
	})

	t.Run("typed nil pointer to Payloads returns error", func(t *testing.T) {
		pls, err := dc.ToPayloads("a")
		require.NoError(t, err)

		var target **commonpb.Payloads
		require.Error(t, dc.FromPayloads(pls, target))
	})

	t.Run("fewer value pointers than payloads does not panic", func(t *testing.T) {
		pls, err := dc.ToPayloads("first", "second", "third")
		require.NoError(t, err)

		var first string
		require.NotPanics(t, func() {
			err = dc.FromPayloads(pls, &first)
		})
		require.NoError(t, err)
		require.Equal(t, "first", first)
	})

	t.Run("zero value pointers does not panic", func(t *testing.T) {
		pls, err := dc.ToPayloads("first", "second")
		require.NoError(t, err)

		require.NotPanics(t, func() {
			err = dc.FromPayloads(pls)
		})
		require.NoError(t, err)
	})
}

func TestToPayloads_EdgeCases(t *testing.T) {
	t.Run("nil fallback defaults to Temporal default converter", func(t *testing.T) {
		dc := NewDataConverter(nil)
		pls, err := dc.ToPayloads("hello")
		require.NoError(t, err)
		require.Len(t, pls.Payloads, 1)

		var got string
		require.NoError(t, dc.FromPayloads(pls, &got))
		require.Equal(t, "hello", got)
	})

	t.Run("single Payloads passes through unchanged", func(t *testing.T) {
		dc := NewDataConverter(converter.GetDefaultDataConverter())
		orig, err := converter.GetDefaultDataConverter().ToPayloads("a", "b")
		require.NoError(t, err)

		got, err := dc.ToPayloads(orig)
		require.NoError(t, err)
		require.Same(t, orig, got)
	})

	t.Run("multiple args with Payloads does not drop sibling arguments", func(t *testing.T) {
		dc := NewDataConverter(converter.GetDefaultDataConverter())
		second, err := converter.GetDefaultDataConverter().ToPayloads("b")
		require.NoError(t, err)

		got, err := dc.ToPayloads("first", second)
		require.NoError(t, err)
		require.Len(t, got.Payloads, 2)
	})
}

type countingCodec struct {
	decodeCalls atomic.Int32
}

func (c *countingCodec) Encode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	return payloads, nil
}

func (c *countingCodec) Decode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	c.decodeCalls.Add(1)
	return payloads, nil
}

type contextTrackingDC struct {
	converter.DataConverter
	lastSerCtx converter.SerializationContext
	gotCtx     bool
	gotWfCtx   bool
	codec      converter.PayloadCodec
}

func (d *contextTrackingDC) WithSerializationContext(ctx converter.SerializationContext) converter.DataConverter {
	clone := *d
	clone.lastSerCtx = ctx
	return &clone
}

func (d *contextTrackingDC) WithContext(context.Context) converter.DataConverter {
	clone := *d
	clone.gotCtx = true
	return &clone
}

func (d *contextTrackingDC) WithWorkflowContext(workflow.Context) converter.DataConverter {
	clone := *d
	clone.gotWfCtx = true
	return &clone
}

func (d *contextTrackingDC) Codec() converter.PayloadCodec {
	return d.codec
}

func TestFromPayloads_BatchesFallbackCodecDecode(t *testing.T) {
	codec := &countingCodec{}
	fallback := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), codec)
	dc := NewDataConverter(fallback)

	pls, err := dc.ToPayloads("one", "two", "three")
	require.NoError(t, err)

	var a, b, c string
	require.NoError(t, dc.FromPayloads(pls, &a, &b, &c))
	require.Equal(t, "one", a)
	require.Equal(t, "two", b)
	require.Equal(t, "three", c)
	require.Equal(t, int32(1), codec.decodeCalls.Load())
}

func TestDataConverter_ForwardsOptionalInterfaces(t *testing.T) {
	codec := &countingCodec{}
	base := &contextTrackingDC{
		DataConverter: converter.GetDefaultDataConverter(),
		codec:         codec,
	}
	dc := NewDataConverter(base)

	provider, ok := dc.(converter.PayloadCodecProvider)
	require.True(t, ok)
	require.Same(t, codec, provider.Codec())

	serCtx := converter.WorkflowSerializationContext{Namespace: "ns", WorkflowID: "wf-1"}
	withSer := converter.WithDataConverterSerializationContext(dc, serCtx)
	wrapped, ok := withSer.(*DataConverter)
	require.True(t, ok)
	tracked, ok := wrapped.DataConverter.(*contextTrackingDC)
	require.True(t, ok)
	require.Equal(t, serCtx, tracked.lastSerCtx)

	ca, ok := dc.(converter.ContextAware)
	require.True(t, ok)
	withCtx := ca.WithContext(t.Context()).(*DataConverter)
	require.True(t, withCtx.DataConverter.(*contextTrackingDC).gotCtx)

	withWf := ca.WithWorkflowContext(nil).(*DataConverter)
	require.True(t, withWf.DataConverter.(*contextTrackingDC).gotWfCtx)
}
