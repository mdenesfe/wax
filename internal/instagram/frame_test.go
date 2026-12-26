package instagram

import (
	"bytes"
	"testing"
)

func TestFrameEncoding(t *testing.T) {
	for _, tc := range []struct {
		name string
		f    frame
		want []byte
	}{
		{"ping", frame{typ: framePing}, []byte{9}},
		{"open without parameters", frame{typ: frameOpen, stream: 1}, []byte{15, 1, 0, 0, 0, 0}},
		{"data", frame{typ: frameData, stream: 0x0102, ackID: 3, body: []byte("hi")},
			[]byte{13, 2, 1, 4, 0, 0, 3, 0, 'h', 'i'}},
		{"data wanting an ack", frame{typ: frameData, ackID: 3, wantAck: true, body: []byte("hi")},
			[]byte{13, 0, 0, 4, 0, 0, 3, 0x80, 'h', 'i'}},
		{"ack", frame{typ: frameAck, stream: 5, ackID: 0x0102}, []byte{12, 5, 0, 2, 0, 0, 2, 1}},
	} {
		got, err := tc.f.appendTo(nil)
		if err != nil || !bytes.Equal(got, tc.want) {
			t.Errorf("%s: got %v, %v; want %v", tc.name, got, err, tc.want)
		}
		back, rest, err := parseFrame(append(got, 0xff))
		if err != nil || !bytes.Equal(rest, []byte{0xff}) {
			t.Errorf("%s: parse: rest %v, %v", tc.name, rest, err)
		}
		if back.typ != tc.f.typ || back.stream != tc.f.stream || back.ackID != tc.f.ackID ||
			back.wantAck != tc.f.wantAck || !bytes.Equal(back.body, tc.f.body) {
			t.Errorf("%s: parsed %+v, want %+v", tc.name, back, tc.f)
		}
	}
}

func TestParseServerFrames(t *testing.T) {
	if f, _, err := parseFrame([]byte{3, 1, 0, 0, 5}); err != nil || f.reason != 5 {
		t.Errorf("drain: %+v, %v", f, err)
	}
	if f, _, err := parseFrame([]byte{16, 1, 0, 1, 0, 0, 4}); err != nil || f.stream != 1 || f.reason != 4 {
		t.Errorf("end with reason: %+v, %v", f, err)
	}
	if f, _, err := parseFrame([]byte{17, 0, 0, 4, 0, 0, 1, 0, 0, 'x'}); err != nil || string(f.body) != "x" {
		t.Errorf("extended data: %+v, %v", f, err)
	}
}

func FuzzParseFrame(f *testing.F) {
	f.Add([]byte{13, 0, 0, 4, 0, 0, 3, 0x80, 'h', 'i'})
	f.Add([]byte{17, 0, 0, 2, 0, 0, 1, 0})
	f.Add([]byte{3, 0, 0, 0})
	f.Fuzz(func(t *testing.T, b []byte) {
		for len(b) > 0 {
			_, rest, err := parseFrame(b)
			if err != nil {
				return
			}
			if len(rest) >= len(b) {
				t.Fatal("no progress")
			}
			b = rest
		}
	})
}
