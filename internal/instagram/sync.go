package instagram

import (
	"encoding/json"
	"errors"
	"fmt"

	"google.golang.org/protobuf/encoding/protowire"
)

// Payloads on the realtime stream are JSON envelopes around a protobuf
// message: field 2 repeats an operation, itself a one-of. Only the fields
// used here are read.
const (
	opSubscribed = 1
	opResnapshot = 2
	opDelta      = 3
	opNoop       = 4
	opFailure    = 5
)

// ErrPosition means the server no longer has the changes since the client's
// position: call Inbox again, whose answer holds the messages in between.
var ErrPosition = errors.New("instagram: inbox position is too old")

// delta is one change of the inbox. Seq orders all changes of an account.
type delta struct {
	Type     string       `json:"__typename"`
	Seq      int64        `json:"uq_seq_id,string"`
	ThreadID string       `json:"thread_fbid"`
	Message  *wireMessage `json:"message"`

	// Changes of a message.
	MessageID string       `json:"message_id"`
	Text      string       `json:"text_body"`
	Reaction  wireReaction `json:"reaction"`
	Folder    Folder       `json:"folder"` // of a conversation that moved
}

// Change is a change of an earlier message or of a conversation.
type Change struct {
	Kind      ChangeKind
	ThreadID  string
	MessageID string
	Text      string   // of an edit
	Reaction  Reaction // of the reaction kinds; without the emoji when removed
	Folder    Folder   // of a move
}

// ChangeKind says what changed.
type ChangeKind string

// Kinds of changes.
const (
	ChangeEdited    ChangeKind = "edited"
	ChangeDeleted   ChangeKind = "deleted"
	ChangeReacted   ChangeKind = "reacted"
	ChangeUnreacted ChangeKind = "unreacted"
	ChangeMoved     ChangeKind = "moved" // the conversation, to another folder
)

// change returns d as a Change, if it is one that is known.
func (d *delta) change(viewer string) (Change, bool) {
	c := Change{ThreadID: d.ThreadID, MessageID: d.MessageID}
	switch d.Type {
	case "SlideUQPPEditMessage":
		c.Kind, c.Text = ChangeEdited, d.Text
	case "SlideUQPPDeleteMessage":
		c.Kind = ChangeDeleted
	case "SlideUQPPCreateReaction":
		c.Kind, c.Reaction = ChangeReacted, d.Reaction.reaction(viewer)
	case "SlideUQPPDeleteReaction":
		c.Kind, c.Reaction = ChangeUnreacted, d.Reaction.reaction(viewer)
	case "SlideUQPPUpdateThreadFolder":
		c.Kind, c.Folder = ChangeMoved, d.Folder
		return c, d.ThreadID != "" && d.Folder != ""
	default:
		return c, false
	}
	return c, d.MessageID != ""
}

func (d *delta) isNewMessage() bool {
	switch d.Type {
	case "SlideUQPPNewMessage", "SlideUQPPNewRavenMessage", "SlideUQPPNewGenieMessage", "SlideUQPPAdminTextMessage":
		return d.Message != nil
	}
	return false
}

type syncPayload struct {
	subscribed bool
	deltas     []delta
}

func parseSyncPayload(b []byte) (syncPayload, error) {
	var out syncPayload
	var envelope struct {
		Payload []byte `json:"payload"`
	}
	if err := json.Unmarshal(b, &envelope); err != nil {
		return out, fmt.Errorf("instagram: sync envelope: %w", err)
	}
	err := eachBytesField(envelope.Payload, func(field protowire.Number, op []byte) error {
		if field != 2 {
			return nil
		}
		return eachBytesField(op, func(kind protowire.Number, body []byte) error {
			switch kind {
			case opSubscribed:
				out.subscribed = true
			case opResnapshot:
				return ErrPosition
			case opDelta:
				return eachBytesField(body, func(f protowire.Number, text []byte) error {
					if f != 2 {
						return nil
					}
					return out.addDeltas(text)
				})
			case opNoop:
			case opFailure:
				return errors.New("instagram: the server reported a sync failure")
			default:
				return fmt.Errorf("instagram: unknown sync operation %d", kind)
			}
			return nil
		})
	})
	return out, err
}

func (p *syncPayload) addDeltas(text []byte) error {
	var results []struct {
		Data struct {
			Deltas []delta `json:"slide_delta_processor"`
		} `json:"data"`
	}
	if err := json.Unmarshal(text, &results); err != nil {
		return fmt.Errorf("instagram: inbox change: %w", err)
	}
	for _, r := range results {
		p.deltas = append(p.deltas, r.Data.Deltas...)
	}
	return nil
}

// eachBytesField calls fn for the length-delimited fields of a protobuf
// message and skips all others.
func eachBytesField(b []byte, fn func(protowire.Number, []byte) error) error {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return fmt.Errorf("instagram: sync payload: %w", protowire.ParseError(n))
		}
		b = b[n:]
		if typ != protowire.BytesType {
			if n = protowire.ConsumeFieldValue(num, typ, b); n < 0 {
				return fmt.Errorf("instagram: sync payload: %w", protowire.ParseError(n))
			}
			b = b[n:]
			continue
		}
		v, n := protowire.ConsumeBytes(b)
		if n < 0 {
			return fmt.Errorf("instagram: sync payload: %w", protowire.ParseError(n))
		}
		if err := fn(num, v); err != nil {
			return err
		}
		b = b[n:]
	}
	return nil
}
