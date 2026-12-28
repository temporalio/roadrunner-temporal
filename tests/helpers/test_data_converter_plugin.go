package helpers

import (
	"sync/atomic"

	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/converter"
)

const (
	CustomDataConverterEncoding   = "json/test-custom"
	UnlistedDataConverterEncoding = "json/test-aaa"
)

// TestDataConverterPlugin implements converter.PayloadConverter and counts payload conversions.
type TestDataConverterPlugin struct {
	delegate         converter.PayloadConverter
	toPayloadCalls   atomic.Int64
	fromPayloadCalls atomic.Int64
}

func (p *TestDataConverterPlugin) Init(Configurer) error {
	p.delegate = converter.NewJSONPayloadConverter()
	return nil
}

func (p *TestDataConverterPlugin) Encoding() string {
	return CustomDataConverterEncoding
}

func (p *TestDataConverterPlugin) ToPayload(value any) (*commonpb.Payload, error) {
	return p.toPayloadWithEncoding(value, CustomDataConverterEncoding)
}

func (p *TestDataConverterPlugin) toPayloadWithEncoding(value any, encoding string) (*commonpb.Payload, error) {
	p.toPayloadCalls.Add(1)
	payload, err := p.delegate.ToPayload(value)
	if err != nil {
		return nil, err
	}
	if payload.Metadata == nil {
		payload.Metadata = make(map[string][]byte, 1)
	}
	payload.Metadata["encoding"] = []byte(encoding)
	return payload, nil
}

func (p *TestDataConverterPlugin) FromPayload(payload *commonpb.Payload, valuePtr any) error {
	p.fromPayloadCalls.Add(1)
	return p.delegate.FromPayload(payload, valuePtr)
}

func (p *TestDataConverterPlugin) ToString(payload *commonpb.Payload) string {
	return p.delegate.ToString(payload)
}

// ToPayloadCalls returns the number of ToPayload calls handled by this converter.
func (p *TestDataConverterPlugin) ToPayloadCalls() int64 {
	return p.toPayloadCalls.Load()
}

// FromPayloadCalls returns the number of FromPayload calls handled by this converter.
func (p *TestDataConverterPlugin) FromPayloadCalls() int64 {
	return p.fromPayloadCalls.Load()
}

// UnlistedDataConverterPlugin is a distinct Endure plugin whose encoding sorts before json/test-custom.
// It verifies that data_converters filtering excludes unlisted converters.
type UnlistedDataConverterPlugin struct {
	TestDataConverterPlugin
}

func (p *UnlistedDataConverterPlugin) Encoding() string {
	return UnlistedDataConverterEncoding
}

func (p *UnlistedDataConverterPlugin) ToPayload(value any) (*commonpb.Payload, error) {
	return p.toPayloadWithEncoding(value, UnlistedDataConverterEncoding)
}
