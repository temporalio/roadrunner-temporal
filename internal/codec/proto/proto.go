package proto

import (
	"context"
	jsonv1 "encoding/json"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"log/slog"
	"slices"
	"strconv"

	protocolV1 "github.com/roadrunner-server/api-go/v6/temporal/v1"
	"github.com/roadrunner-server/errors"
	"github.com/roadrunner-server/pool/v2/payload"
	"github.com/temporalio/roadrunner-temporal/v6/internal"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"google.golang.org/protobuf/proto"
)

const maxPooledBufSize = 64 * 1024

// Codec uses protobuf to exchange messages with underlying workers.
type Codec struct {
	log *slog.Logger
	dc  converter.DataConverter
	// jsonOpts keeps the v1 semantics that the PHP SDK wire format depends on:
	// durations as nanoseconds, case-insensitive field names, and legacy omitempty.
	jsonOpts json.Options
}

// NewCodec creates a protobuf communication codec.
func NewCodec(log *slog.Logger, dc converter.DataConverter) *Codec {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if dc == nil {
		dc = converter.GetDefaultDataConverter()
	}

	return &Codec{
		log:      log,
		dc:       dc,
		jsonOpts: jsonv1.DefaultOptionsV1(),
	}
}

// Encode serializes the context header and protobuf message frame into p.
func (c *Codec) Encode(ctx *internal.Context, p *payload.Payload, msg ...*internal.Message) error {
	const op = errors.Op("proto_codec_encode")
	if ctx == nil {
		return errors.E(op, errors.Str("context must not be nil"))
	}
	if p == nil {
		return errors.E(op, errors.Str("payload must not be nil"))
	}

	msgs := make([]protocolV1.Message, len(msg))
	ptrs := make([]*protocolV1.Message, len(msg))
	debugEnabled := c.log.Enabled(context.Background(), slog.LevelDebug)

	for i := range msg {
		if msg[i] == nil {
			return errors.E(op, errors.Errorf("message at index %d must not be nil", i))
		}
		pm := &msgs[i]
		if err := c.packMessage(msg[i], ctx, pm); err != nil {
			return err
		}
		ptrs[i] = pm

		if debugEnabled {
			c.log.Debug("outgoing message", "id", pm.Id, "command", pm.Command, "options", string(pm.Options))
		}
	}

	var ctxBuf []byte
	if cap(p.Context) <= maxPooledBufSize {
		ctxBuf = p.Context[:0]
	}

	var err error
	p.Context, err = c.marshalContext(ctxBuf, ctx)
	if err != nil {
		return errors.E(errors.Op("encode_context"), err)
	}

	var bodyBuf []byte
	if cap(p.Body) <= maxPooledBufSize {
		bodyBuf = p.Body[:0]
	}

	request := protocolV1.Frame{Messages: ptrs}
	p.Body, err = proto.MarshalOptions{}.MarshalAppend(bodyBuf, &request)
	if err != nil {
		return errors.E(errors.Op("encode_payload"), err)
	}

	if debugEnabled {
		c.log.Debug("outgoing frame", "context", string(p.Context), "body_bytes", len(p.Body))
	}

	return nil
}

// Decode deserializes a protobuf frame from pld into result.
func (c *Codec) Decode(pld *payload.Payload, result *[]*internal.Message) error {
	if result == nil {
		return errors.E(errors.Op("codec_parse_response"), errors.Str("result destination must not be nil"))
	}
	if pld == nil || len(pld.Body) == 0 {
		// Worker is inactive or closed.
		return nil
	}

	var response protocolV1.Frame
	if err := proto.Unmarshal(pld.Body, &response); err != nil {
		return errors.E(errors.Op("codec_parse_response"), err)
	}

	n := len(response.Messages)
	if n == 0 {
		return nil
	}

	origLen := len(*result)
	*result = slices.Grow(*result, n)
	msgs := make([]internal.Message, n)
	debugEnabled := c.log.Enabled(context.Background(), slog.LevelDebug)

	for i, f := range response.Messages {
		if err := c.parseMessageInto(f, &msgs[i]); err != nil {
			clear((*result)[origLen:])
			*result = (*result)[:origLen]
			return err
		}

		if debugEnabled {
			c.log.Debug("received message",
				"command", f.GetCommand(),
				"id", msgs[i].ID,
				"options", string(f.GetOptions()),
			)
		}

		*result = append(*result, &msgs[i])
	}

	return nil
}

// DecodeWorkerInfo decodes the initial GetWorkerInfo reply (ID 0) into wi.
func (c *Codec) DecodeWorkerInfo(p *payload.Payload, wi *[]*internal.WorkerInfo) error {
	const op = errors.Op("workflow_fetch_wf_info")

	if wi == nil {
		return errors.E(op, errors.Str("worker info destination must not be nil"))
	}

	info := make([]*internal.Message, 0, 1)
	if err := c.Decode(p, &info); err != nil {
		return err
	}

	if len(info) != 1 {
		c.log.Error("received not valid workflow info", "data", info)
		return errors.E(op, errors.Str("unable to read worker info"))
	}

	if info[0].ID != 0 {
		return errors.E(op, errors.Errorf("fetch confirmation missing, need ID: 0, got: %d", info[0].ID))
	}

	if info[0].Failure != nil {
		return temporal.GetDefaultFailureConverter().FailureToError(info[0].Failure)
	}

	payloads := info[0].Payloads.GetPayloads()
	origLen := len(*wi)
	*wi = slices.Grow(*wi, len(payloads))

	for i := range payloads {
		tmp := &internal.WorkerInfo{}
		if err := c.dc.FromPayload(payloads[i], tmp); err != nil {
			clear((*wi)[origLen:])
			*wi = (*wi)[:origLen]
			return errors.E(op, err)
		}
		*wi = append(*wi, tmp)
	}

	return nil
}

func (c *Codec) marshalContext(dst []byte, ctx *internal.Context) ([]byte, error) {
	if needsV1Escape(ctx.TaskQueue) || needsV1Escape(ctx.TickTime) || needsV1Escape(ctx.RrID) {
		return json.Marshal(ctx, c.jsonOpts)
	}

	if cap(dst) < 128 {
		dst = make([]byte, 0, 128)
	}
	dst = append(dst, '{')

	var err error
	if ctx.TaskQueue != "" {
		dst = append(dst, `"taskQueue":`...)
		dst, err = jsontext.AppendQuote(dst, ctx.TaskQueue)
		if err != nil {
			return json.Marshal(ctx, c.jsonOpts)
		}
		dst = append(dst, ',')
	}
	if ctx.TickTime != "" {
		dst = append(dst, `"tickTime":`...)
		dst, err = jsontext.AppendQuote(dst, ctx.TickTime)
		if err != nil {
			return json.Marshal(ctx, c.jsonOpts)
		}
		dst = append(dst, ',')
	}
	if ctx.Replay {
		dst = append(dst, `"replay":true,`...)
	}
	if ctx.HistoryLen != 0 {
		dst = append(dst, `"history_length":`...)
		dst = strconv.AppendInt(dst, int64(ctx.HistoryLen), 10)
		dst = append(dst, ',')
	}
	if ctx.HistorySize != 0 {
		dst = append(dst, `"history_size":`...)
		dst = strconv.AppendInt(dst, int64(ctx.HistorySize), 10)
		dst = append(dst, ',')
	}

	dst = append(dst, `"rr_id":`...)
	dst, err = jsontext.AppendQuote(dst, ctx.RrID)
	if err != nil {
		return json.Marshal(ctx, c.jsonOpts)
	}
	dst = append(dst, `,"continue_as_new_suggested":`...)
	dst = strconv.AppendBool(dst, ctx.ContinueAsNewSuggested)
	dst = append(dst, '}')

	return dst, nil
}

func needsV1Escape(s string) bool {
	for i := range len(s) {
		b := s[i]
		if b < 0x20 || b == '<' || b == '>' || b == '&' {
			return true
		}
		if b == 0xe2 && i+2 < len(s) && s[i+1] == 0x80 && (s[i+2] == 0xa8 || s[i+2] == 0xa9) {
			return true
		}
	}

	return false
}

func (c *Codec) packMessage(msg *internal.Message, ctx *internal.Context, protoMsg *protocolV1.Message) error {
	var err error

	protoMsg.Id = msg.ID
	protoMsg.Payloads = msg.Payloads
	protoMsg.Failure = msg.Failure
	protoMsg.Header = msg.Header
	protoMsg.HistoryLength = int64(ctx.HistoryLen)
	protoMsg.RunId = ctx.RrID
	if msg.WorkflowWorkerPID < 0 {
		protoMsg.Wwpid = 0
	} else {
		protoMsg.Wwpid = uint64(msg.WorkflowWorkerPID)
	}
	protoMsg.TaskQueue = ctx.TaskQueue
	protoMsg.TickTime = ctx.TickTime
	protoMsg.Replay = ctx.Replay
	protoMsg.ContinueAsNewSuggested = ctx.ContinueAsNewSuggested
	protoMsg.HistorySize = int64(ctx.HistorySize)

	if msg.Command != nil {
		protoMsg.Command, err = internal.CommandName(msg.Command)
		if err != nil {
			return err
		}

		protoMsg.Options, err = json.Marshal(msg.Command, c.jsonOpts)
		if err != nil {
			return errors.E(errors.Op("pack_message"), err)
		}
	}

	return nil
}

func (c *Codec) parseMessageInto(frame *protocolV1.Message, msg *internal.Message) error {
	const op = errors.Op("proto_codec_parse_message")

	*msg = internal.Message{
		ID:       frame.GetId(),
		Payloads: frame.GetPayloads(),
		Failure:  frame.GetFailure(),
		Header:   frame.GetHeader(),
	}

	cmdName := frame.GetCommand()
	if cmdName == "" {
		return nil
	}

	cmd, err := internal.InitCommand(cmdName)
	if err != nil {
		return errors.E(op, err)
	}

	opts := frame.GetOptions()
	if len(opts) == 0 {
		switch cmd.(type) {
		case *internal.CompleteWorkflow, *internal.Panic:
			msg.Command = cmd
			return nil
		default:
			return errors.E(op, errors.Errorf("empty options for command %q", cmdName))
		}
	}

	if err = json.Unmarshal(opts, cmd, c.jsonOpts); err != nil {
		return errors.E(op, err)
	}

	msg.Command = cmd
	return nil
}
