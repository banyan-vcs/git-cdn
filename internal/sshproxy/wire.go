package sshproxy

import (
	"errors"
	"fmt"
	"io"
	"strconv"

	"gitlab.com/banyan-vcs/git-cdn/internal/protocol"
)

type packet struct {
	raw, data []byte
	control   int
}

func readPacket(r io.Reader) (packet, error) {
	header := make([]byte, 4)
	if _, err := io.ReadFull(r, header); err != nil {
		return packet{}, err
	}
	n, err := strconv.ParseUint(string(header), 16, 16)
	if err != nil {
		return packet{}, fmt.Errorf("invalid Git packet header")
	}
	if n <= 2 {
		return packet{raw: header, control: int(n)}, nil
	}
	if n < 4 || n > protocol.MaxPacketSize {
		return packet{}, fmt.Errorf("invalid Git packet length")
	}
	data := make([]byte, int(n)-4)
	if _, err := io.ReadFull(r, data); err != nil {
		return packet{}, err
	}
	return packet{raw: append(header, data...), data: data, control: -1}, nil
}

// errMessageTooLarge reports a message past its byte or packet bound. The
// data returned with it is everything read up to and including the packet
// that crossed the bound, so a caller that passes the stream on can hand
// the client the whole message.
var errMessageTooLarge = errors.New("git message exceeds byte limit")

func readMessage(r io.Reader, max int64) ([]byte, error) {
	return readBoundedMessage(r, max, int(max/4))
}

func readBoundedMessage(r io.Reader, max int64, maxPackets int) ([]byte, error) {
	var data []byte
	for count := 0; count < maxPackets; count++ {
		p, err := readPacket(r)
		if err != nil {
			return nil, err
		}
		if int64(len(data)+len(p.raw)) > max {
			return append(data, p.raw...), errMessageTooLarge
		}
		data = append(data, p.raw...)
		if p.control == 0 || p.control == 2 {
			return data, nil
		}
	}
	return data, errMessageTooLarge
}
