package dataconverter

import (
	"context"
	"errors"
	"slices"

	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/workflow"
)

var (
	_ converter.DataConverter                         = (*DataConverter)(nil)
	_ converter.DataConverterWithSerializationContext = (*DataConverter)(nil)
	_ converter.PayloadCodecProvider                  = (*DataConverter)(nil)
	_ converter.ContextAware                          = (*DataConverter)(nil)
)

// DataConverter wraps a Temporal DataConverter to pass raw *commonpb.Payloads directly.
type DataConverter struct {
	converter.DataConverter
}

// NewDataConverter creates a DataConverter that wraps fallback.
// When fallback is nil, it uses converter.GetDefaultDataConverter().
func NewDataConverter(fallback converter.DataConverter) converter.DataConverter {
	if fallback == nil {
		fallback = converter.GetDefaultDataConverter()
	}

	return &DataConverter{DataConverter: fallback}
}

func (r *DataConverter) fallback() converter.DataConverter {
	if r.DataConverter == nil {
		return converter.GetDefaultDataConverter()
	}

	return r.DataConverter
}

// ToPayloads converts a list of values.
// A single *commonpb.Payloads argument passes through unchanged.
func (r *DataConverter) ToPayloads(values ...any) (*commonpb.Payloads, error) {
	if len(values) == 1 {
		if aggregated, ok := values[0].(*commonpb.Payloads); ok {
			return aggregated, nil
		}
	}

	return r.fallback().ToPayloads(values...)
}

// FromPayloads converts payloads into valuePtrs.
// A single **commonpb.Payloads target receives a shallow clone of the payload slice.
func (r *DataConverter) FromPayloads(payloads *commonpb.Payloads, valuePtrs ...any) error {
	if payloads == nil {
		return nil
	}

	if len(valuePtrs) == 1 {
		if input, ok := valuePtrs[0].(**commonpb.Payloads); ok {
			if input == nil {
				return errors.New("nil pointer to *commonpb.Payloads")
			}

			*input = &commonpb.Payloads{
				Payloads: slices.Clone(payloads.Payloads),
			}
			return nil
		}
	}

	return r.fallback().FromPayloads(payloads, valuePtrs...)
}

// WithSerializationContext forwards serialization context when the wrapped converter supports it.
func (r *DataConverter) WithSerializationContext(ctx converter.SerializationContext) converter.DataConverter {
	dc, ok := r.fallback().(converter.DataConverterWithSerializationContext)
	if !ok {
		return r
	}

	next := dc.WithSerializationContext(ctx)
	if next == nil {
		return r
	}

	return &DataConverter{DataConverter: next}
}

// Codec exposes the wrapped PayloadCodec when the wrapped converter implements PayloadCodecProvider.
func (r *DataConverter) Codec() converter.PayloadCodec {
	if provider, ok := r.fallback().(converter.PayloadCodecProvider); ok {
		return provider.Codec()
	}

	return nil
}

// WithWorkflowContext forwards workflow context when the wrapped converter implements ContextAware.
func (r *DataConverter) WithWorkflowContext(ctx workflow.Context) converter.DataConverter {
	ca, ok := r.fallback().(converter.ContextAware)
	if !ok {
		return r
	}

	next := ca.WithWorkflowContext(ctx)
	if next == nil {
		return r
	}

	return &DataConverter{DataConverter: next}
}

// WithContext forwards context when the wrapped converter implements ContextAware.
func (r *DataConverter) WithContext(ctx context.Context) converter.DataConverter {
	ca, ok := r.fallback().(converter.ContextAware)
	if !ok {
		return r
	}

	next := ca.WithContext(ctx)
	if next == nil {
		return r
	}

	return &DataConverter{DataConverter: next}
}
