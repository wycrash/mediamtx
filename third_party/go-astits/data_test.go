package astits

import (
	"bytes"
	"testing"

	"github.com/asticode/go-astikit"
	"github.com/stretchr/testify/assert"
)

func TestParseData(t *testing.T) {
	// Init
	pm := newProgramMap()
	esm := newElementaryStreamMap()
	ps := []*Packet{}

	// Custom parser
	cds := []*DemuxerData{{PID: 1}}
	var c = func(ps []*Packet) (o []*DemuxerData, skip bool, err error) {
		o = cds
		skip = true
		return
	}
	ds, err := parseData(ps, c, pm, esm)
	assert.NoError(t, err)
	assert.Equal(t, cds, ds)

	// Do nothing for CAT
	ps = []*Packet{{Header: PacketHeader{PID: PIDCAT}}}
	ds, err = parseData(ps, nil, pm, esm)
	assert.NoError(t, err)
	assert.Empty(t, ds)

	// PES
	p := pesWithHeaderBytes()
	ps = []*Packet{
		{
			Header:  PacketHeader{PID: uint16(256)},
			Payload: p[:33],
		},
		{
			Header:  PacketHeader{PID: uint16(256)},
			Payload: p[33:],
		},
	}
	ds, err = parseData(ps, nil, pm, esm)
	assert.NoError(t, err)
	assert.Equal(t, []*DemuxerData{
		{
			FirstPacket: &Packet{Header: ps[0].Header, AdaptationField: ps[0].AdaptationField},
			PES:         pesWithHeader(),
			PID:         uint16(256),
		}}, ds)

	// PSI
	pm.setUnlocked(uint16(256), uint16(1))
	p = psiBytes()
	ps = []*Packet{
		{
			Header:  PacketHeader{PID: uint16(256)},
			Payload: p[:33],
		},
		{
			Header:  PacketHeader{PID: uint16(256)},
			Payload: p[33:],
		},
	}
	ds, err = parseData(ps, nil, pm, esm)
	assert.NoError(t, err)
	assert.Equal(t, psi.toData(
		&Packet{Header: ps[0].Header, AdaptationField: ps[0].AdaptationField},
		uint16(256),
	), ds)
}

func TestIsPSIPayload(t *testing.T) {
	pm := newProgramMap()
	esm := newElementaryStreamMap()
	var pids []int
	for i := 0; i <= 255; i++ {
		if isPSIPayload(uint16(i), pm, esm) {
			pids = append(pids, i)
		}
	}
	assert.Equal(t, []int{0, 16, 17, 18, 19, 20, 30, 31}, pids)
	pm.setUnlocked(uint16(1), uint16(0))
	assert.True(t, isPSIPayload(uint16(1), pm, esm))

	esm.setUnlocked(uint16(256), uint16(1))
	assert.False(t, isPSIPayload(uint16(256), pm, esm))
	esm.setUnlocked(uint16(0x11), uint16(1))
	assert.False(t, isPSIPayload(uint16(0x11), pm, esm))
}

func TestIsPESPayload(t *testing.T) {
	buf := &bytes.Buffer{}
	w := astikit.NewBitsWriter(astikit.BitsWriterOptions{Writer: buf})
	w.Write("0000000000000001")
	assert.False(t, isPESPayload(buf.Bytes()))
	buf.Reset()
	w.Write("000000000000000000000001")
	assert.True(t, isPESPayload(buf.Bytes()))
}

// pesPrefix builds start_code(000001) + stream_id + packet_length + optional body.
func pesPrefix(streamID byte, packetLength uint16, body []byte) []byte {
	out := []byte{0x00, 0x00, 0x01, streamID, byte(packetLength >> 8), byte(packetLength)}
	return append(out, body...)
}

func TestIsPESCompletePacketLength(t *testing.T) {
	// PacketLength=4 → need 6+4=10 bytes total
	body := []byte{0x80, 0x00, 0x00, 0xff} // minimal optional header stuffing as payload bytes
	full := pesPrefix(0xc0, 4, body)

	assert.False(t, isPESComplete([]*Packet{{Payload: full[:9]}}))
	assert.True(t, isPESComplete([]*Packet{{Payload: full}}))

	// Spanning multiple packets
	assert.False(t, isPESComplete([]*Packet{
		{Payload: full[:4]},
		{Payload: full[4:7]},
	}))
	assert.True(t, isPESComplete([]*Packet{
		{Payload: full[:4]},
		{Payload: full[4:7]},
		{Payload: full[7:]},
	}))
}

func TestIsPESCompleteHeaderSplit(t *testing.T) {
	full := pesPrefix(0xc0, 4, []byte{0x80, 0x00, 0x00, 0xff})

	// Header itself split across packets (< 6 bytes in first)
	ps := []*Packet{{Payload: full[:3]}}
	expected, ready := peekPESExpectedPayloadLen(ps)
	assert.False(t, ready)
	assert.Equal(t, 0, expected)
	assert.False(t, isPESComplete(ps))

	ps = []*Packet{{Payload: full[:3]}, {Payload: full[3:6]}}
	expected, ready = peekPESExpectedPayloadLen(ps)
	assert.True(t, ready)
	assert.Equal(t, 10, expected)
	assert.False(t, isPESComplete(ps))

	ps = append(ps, &Packet{Payload: full[6:]})
	assert.True(t, isPESComplete(ps))
}

func TestIsPESCompletePacketLengthZero(t *testing.T) {
	// Video-style PES: PacketLength=0 → never complete by length
	full := pesPrefix(0xe0, 0, []byte{0x80, 0x00, 0x00, 0x01, 0x02, 0x03})
	assert.True(t, isPESPayload(full))

	expected, ready := peekPESExpectedPayloadLen([]*Packet{{Payload: full}})
	assert.True(t, ready)
	assert.Equal(t, -1, expected)
	assert.False(t, isPESComplete([]*Packet{{Payload: full}}))
	assert.False(t, isPESComplete([]*Packet{
		{Payload: full[:5]},
		{Payload: full[5:]},
		{Payload: []byte{0xaa, 0xbb}},
	}))
}
