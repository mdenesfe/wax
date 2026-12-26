package instagram

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// The realtime gateway (gateway.instagram.com) multiplexes numbered streams
// over one WebSocket. A binary message holds one or more frames; every frame
// starts with a type byte and all integers are little endian.
type frameType byte

const (
	frameDrain        frameType = 3  // u24 length (1), reason byte: reconnect
	frameDeauth       frameType = 4  // no body
	framePing         frameType = 9  // no body
	framePong         frameType = 10 // no body
	frameAck          frameType = 12 // stream, u24 length (2), ack id
	frameData         frameType = 13 // stream, u24 length, ack id, payload
	frameEnd          frameType = 14 // stream
	frameOpen         frameType = 15 // stream, u24 length, JSON parameters
	frameEndReason    frameType = 16 // stream, u24 length, reason byte
	frameDataExtended frameType = 17 // as frameData, a content type byte before the payload
)

const (
	maxU24 = 1<<24 - 1
	// ackWanted is the top bit of a data frame's ack id field.
	ackWanted = 1 << 15
)

var errShortFrame = errors.New("instagram: truncated gateway frame")

// frame is a decoded gateway frame. Which fields are set depends on typ.
type frame struct {
	typ     frameType
	stream  uint16
	ackID   uint16
	wantAck bool
	reason  byte   // drain and end frames
	body    []byte // data payload or open parameters; aliases the input
}

func appendHeader(dst []byte, typ frameType, stream uint16, length int) []byte {
	dst = append(dst, byte(typ))
	dst = binary.LittleEndian.AppendUint16(dst, stream)
	return append(dst, byte(length), byte(length>>8), byte(length>>16))
}

// appendTo encodes the frame types a client sends.
func (f frame) appendTo(dst []byte) ([]byte, error) {
	if len(f.body) > maxU24-2 {
		return nil, fmt.Errorf("instagram: gateway payload of %d bytes is too large", len(f.body))
	}
	switch f.typ {
	case framePing, framePong:
		return append(dst, byte(f.typ)), nil
	case frameAck:
		return binary.LittleEndian.AppendUint16(appendHeader(dst, f.typ, f.stream, 2), f.ackID), nil
	case frameOpen:
		return append(appendHeader(dst, f.typ, f.stream, len(f.body)), f.body...), nil
	case frameData:
		id := f.ackID &^ ackWanted
		if f.wantAck {
			id |= ackWanted
		}
		dst = appendHeader(dst, f.typ, f.stream, 2+len(f.body))
		return append(binary.LittleEndian.AppendUint16(dst, id), f.body...), nil
	default:
		return nil, fmt.Errorf("instagram: cannot encode gateway frame type %d", f.typ)
	}
}

// parseFrame decodes the first frame in b and returns the bytes after it.
func parseFrame(b []byte) (f frame, rest []byte, err error) {
	if len(b) == 0 {
		return f, nil, errShortFrame
	}
	f.typ = frameType(b[0])
	b = b[1:]
	switch f.typ {
	case framePing, framePong, frameDeauth:
		return f, b, nil
	case frameDrain, frameEnd, frameAck, frameData, frameDataExtended, frameOpen, frameEndReason:
	default:
		// The length of an unknown type is unknown too, so what follows it in
		// the message cannot be found.
		return f, nil, fmt.Errorf("instagram: unknown gateway frame type %d", f.typ)
	}
	if f.typ != frameDrain {
		if len(b) < 2 {
			return f, nil, errShortFrame
		}
		f.stream = binary.LittleEndian.Uint16(b)
		b = b[2:]
	}
	if f.typ == frameEnd {
		return f, b, nil
	}
	if len(b) < 3 {
		return f, nil, errShortFrame
	}
	n := int(b[0]) | int(b[1])<<8 | int(b[2])<<16
	b = b[3:]
	if len(b) < n {
		return f, nil, errShortFrame
	}
	body, rest := b[:n], b[n:]
	switch f.typ {
	case frameDrain, frameEndReason:
		if n < 1 {
			return f, nil, errShortFrame
		}
		f.reason = body[0]
	case frameOpen:
		f.body = body
	case frameAck, frameData, frameDataExtended:
		if n < 2 {
			return f, nil, errShortFrame
		}
		id := binary.LittleEndian.Uint16(body)
		f.ackID, f.wantAck = id&^ackWanted, id&ackWanted != 0
		body = body[2:]
		if f.typ == frameDataExtended {
			if len(body) < 1 {
				return f, nil, errShortFrame
			}
			body = body[1:]
		}
		if f.typ != frameAck {
			f.body = body
		}
	}
	return f, rest, nil
}
