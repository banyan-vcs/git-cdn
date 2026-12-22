package protocol

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

// frame wraps payload in a side-band packet of the given band.
func frame(band byte, payload []byte) []byte {
	return Encode(string(append([]byte{band}, payload...)))
}

func section(name string, packets ...[]byte) []byte {
	var out bytes.Buffer
	out.Write(Encode(name))
	for _, packet := range packets {
		out.Write(packet)
	}
	return out.Bytes()
}

// packAnswer is an upload-pack v2 answer as it comes off a connection: a
// section that is not the pack, a delimiter, the pack in three frames and
// a closing packet.
var packAnswer = func() []byte {
	var out bytes.Buffer
	out.Write(section("acknowledgments\n", Encode("NAK\n")))
	out.WriteString("0001")
	out.Write(section("packfile\n", frame(2, []byte("progress")), frame(1, []byte("PACK")), frame(1, []byte("payload")), frame(1, nil)))
	out.WriteString("0000")
	return out.Bytes()
}()

func TestPackStreamUnwrapsThePackFromAnySplit(t *testing.T) {
	// What follows the closing packet is another message, not looked at.
	answer := append(append([]byte{}, packAnswer...), []byte("later message")...)
	for _, size := range []int{1, 2, 7, 13, 64 << 10} {
		var pack bytes.Buffer
		stream := &PackStream{Sink: &pack}
		for rest := answer; len(rest) > 0; {
			take := min(size, len(rest))
			if err := stream.Feed(rest[:take]); err != nil {
				t.Fatalf("Feed: %v", err)
			}
			rest = rest[take:]
		}
		if err := stream.End(); err != nil {
			t.Fatalf("piece %d: End: %v", size, err)
		}
		if !stream.Ended() {
			t.Fatalf("piece %d: the closing packet did not end the answer", size)
		}
		if got := pack.String(); got != "PACKpayload" {
			t.Fatalf("piece %d: pack %q", size, got)
		}
	}
}

func TestPackStreamAnswers(t *testing.T) {
	closed := func(packets ...[]byte) []byte {
		return append(bytes.Join(packets, nil), []byte("0000")...)
	}
	for _, tc := range []struct {
		name   string
		answer []byte
		max    int64
		err    error
		pack   string
	}{
		{name: "a pack alone", answer: closed(section("packfile\n", frame(1, []byte("PACK")))), pack: "PACK"},
		{name: "no pack", answer: closed(section("acknowledgments\n", Encode("NAK\n"))), err: ErrNoPack},
		{name: "an empty pack", answer: closed(section("packfile\n", frame(1, nil))), err: ErrNoPack},
		{name: "cut inside a packet", answer: section("packfile\n", frame(1, []byte("PACK")))[:14], err: io.ErrUnexpectedEOF},
		// What went to the sink before the answer failed stays there; the
		// pack is incomplete and Git rejects it.
		{name: "ended without the closing packet", answer: section("packfile\n", frame(1, []byte("PACK"))), err: io.ErrUnexpectedEOF, pack: "PACK"},
		{name: "nothing at all", answer: nil, err: io.ErrUnexpectedEOF},
		{name: "a failure announced on the error band", answer: closed(section("packfile\n", frame(1, []byte("PACK")), frame(3, []byte("fatal: not our ref")))), err: ErrPackReported, pack: "PACK"},
		{name: "past the byte limit", answer: closed(section("packfile\n", frame(1, []byte("PACK")))), max: 3, err: ErrPackTooLarge},
		{name: "at the byte limit", answer: closed(section("packfile\n", frame(1, []byte("PACK")))), max: 4, pack: "PACK"},
		{name: "not a packet", answer: []byte("nope\n"), err: ErrPackFraming},
		{name: "the reserved length", answer: []byte("0003"), err: ErrPackFraming},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var pack bytes.Buffer
			stream := &PackStream{Sink: &pack, Max: tc.max}
			fed, ended := stream.Feed(tc.answer), stream.End()
			if tc.err == nil {
				if fed != nil || ended != nil {
					t.Fatalf("errors %v, %v", fed, ended)
				}
			} else if !errors.Is(fed, tc.err) && !errors.Is(ended, tc.err) {
				t.Fatalf("errors %v, %v; wanted %v", fed, ended, tc.err)
			}
			if pack.String() != tc.pack {
				t.Fatalf("pack %q, wanted %q", pack.String(), tc.pack)
			}
		})
	}
}

// A failure ends the feeding: what follows is neither unwrapped nor sent on.
func TestPackStreamStopsFeedingAfterAFailure(t *testing.T) {
	var pack bytes.Buffer
	stream := &PackStream{Sink: &pack}
	answer := section("packfile\n", frame(1, []byte("PACK")), frame(3, []byte("fatal")))
	if err := stream.Feed(answer); !errors.Is(err, ErrPackReported) {
		t.Fatalf("Feed: %v", err)
	}
	if err := stream.Feed(append(answer, frame(1, []byte("later"))...)); err != nil {
		t.Fatalf("Feed after the failure: %v", err)
	}
	if pack.String() != "PACK" {
		t.Fatalf("pack %q", pack.String())
	}
}

func TestPeekPacketLeavesTheAnswerInTheReader(t *testing.T) {
	buffered := bufio.NewReaderSize(strings.NewReader(string(packAnswer)), 64<<10)
	packet, err := PeekPacket(buffered)
	if err != nil {
		t.Fatalf("PeekPacket: %v", err)
	}
	if string(packet) != string(Encode("acknowledgments\n")) {
		t.Fatalf("packet %q", packet)
	}
	if rest, err := io.ReadAll(buffered); err != nil || string(rest) != string(packAnswer) {
		t.Fatalf("the answer was consumed: %q %v", rest, err)
	}
	first, err := PeekPacket(bufio.NewReaderSize(strings.NewReader("0000"), 64<<10))
	if err != nil || string(first) != "0000" {
		t.Fatalf("a closing packet first: %q %v", first, err)
	}
	if _, err := PeekPacket(bufio.NewReaderSize(strings.NewReader(""), 64<<10)); !errors.Is(err, io.EOF) {
		t.Fatalf("an empty answer: %v", err)
	}
}
