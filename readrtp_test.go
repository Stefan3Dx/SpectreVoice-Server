package main

import (
	"bytes"
	"io"
	"testing"

	"github.com/pion/interceptor"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

// fakeRTP serves marshaled packets, the list [loops] times, then io.EOF.
type fakeRTP struct {
	pkts  [][]byte
	i     int
	loops int
}

func (f *fakeRTP) Read(b []byte) (int, interceptor.Attributes, error) {
	if f.i >= len(f.pkts)*f.loops {
		return 0, nil, io.EOF
	}
	p := f.pkts[f.i%len(f.pkts)]
	f.i++
	return copy(b, p), nil, nil
}

// oldReadRTP is what pion's TrackRemote.ReadRTP did for each packet: a buffer and a Packet every time.
func oldReadRTP(r rtpReader, handle func(p *rtp.Packet) bool) {
	for {
		b := make([]byte, 1460)
		n, _, err := r.Read(b)
		if err != nil {
			return
		}
		p := &rtp.Packet{}
		if p.Unmarshal(b[:n]) != nil {
			return
		}
		if !handle(p) {
			return
		}
	}
}

func testFeed(t testing.TB) *feed {
	t.Helper()
	codec := webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}
	local, err := webrtc.NewTrackLocalStaticRTP(codec, "v", "s")
	if err != nil {
		t.Fatal(err)
	}
	return &feed{local: local, kind: webrtc.RTPCodecTypeVideo, codec: codec}
}

func videoPackets(t testing.TB, n int) [][]byte {
	t.Helper()
	out := make([][]byte, n)
	for i := range out {
		p := &rtp.Packet{Header: rtp.Header{Version: 2, Marker: i%7 == 6, PayloadType: 96, SequenceNumber: uint16(65530 + i), Timestamp: uint32(0xfffff000 + i*3000), SSRC: 0x1234}, Payload: bytes.Repeat([]byte{byte(i)}, 900+i%300)}
		switch i % 4 {
		case 1: // a header extension
			p.Header.Extension = true
			p.Header.ExtensionProfile = 0xBEDE
			if err := p.Header.SetExtension(1, []byte{1, 2, 3, 4}); err != nil {
				t.Fatal(err)
			}
		case 2: // contributing sources
			p.Header.CSRC = []uint32{7, 8}
		}
		b, err := p.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		out[i] = b
	}
	return out
}

// What the feed sends on is the same bytes whether the packet came from ReadRTP or from the reused packet,
// the numbers rewritten for a streamer that came back included.
func TestReadRTPSameBytesAsReadRTP(t *testing.T) {
	pkts := videoPackets(t, 40)
	srcA, srcB := new(webrtc.PeerConnection), new(webrtc.PeerConnection)
	run := func(read func(rtpReader, func(*rtp.Packet) bool)) [][]byte {
		f := testFeed(t)
		var got [][]byte
		for _, src := range []*webrtc.PeerConnection{srcA, srcB} { // the second is a streamer that came back
			read(&fakeRTP{pkts: pkts, loops: 1}, func(p *rtp.Packet) bool {
				if err := f.write(src, p); err != nil {
					t.Fatal(err)
				}
				b, err := p.Marshal() // as WriteRTP gives it to the binding
				if err != nil {
					t.Fatal(err)
				}
				got = append(got, b)
				return true
			})
		}
		return got
	}
	want, got := run(oldReadRTP), run(readRTP)
	if len(want) != 80 || len(got) != len(want) {
		t.Fatalf("packets: %d old, %d new", len(want), len(got))
	}
	for i := range want {
		if !bytes.Equal(want[i], got[i]) {
			t.Fatalf("packet %d differs:\n%x\n%x", i, want[i], got[i])
		}
	}
	// The renumbering really happened: the second streamer's first packet follows the first one's last
	var a, b rtp.Packet
	if a.Unmarshal(got[39]) != nil || b.Unmarshal(got[40]) != nil || b.SequenceNumber != a.SequenceNumber+1 {
		t.Fatalf("seq %d then %d", a.SequenceNumber, b.SequenceNumber)
	}
}

func TestReadRTPStopsAndSkipsBadPackets(t *testing.T) {
	pkts := append(videoPackets(t, 3), []byte{1, 2, 3}) // the last doesn't parse
	n := 0
	readRTP(&fakeRTP{pkts: pkts, loops: 2}, func(*rtp.Packet) bool { n++; return true })
	if n != 6 {
		t.Fatalf("handled %d, want 6 (bad ones skipped, the read goes on)", n)
	}
	n = 0
	readRTP(&fakeRTP{pkts: pkts, loops: 2}, func(*rtp.Packet) bool { n++; return n < 2 })
	if n != 2 {
		t.Fatalf("handle's false should stop: %d", n)
	}
}

func benchForward(b *testing.B, read func(rtpReader, func(*rtp.Packet) bool)) {
	pkts := videoPackets(b, 64)
	f := testFeed(b)
	src := new(webrtc.PeerConnection)
	b.ReportAllocs()
	b.SetBytes(1050)
	b.ResetTimer()
	read(&fakeRTP{pkts: pkts, loops: b.N/len(pkts) + 1}, func(p *rtp.Packet) bool {
		_ = f.write(src, p)
		return true
	})
}

func BenchmarkForwardReadRTP(b *testing.B) { benchForward(b, oldReadRTP) }
func BenchmarkForwardReused(b *testing.B)  { benchForward(b, readRTP) }
