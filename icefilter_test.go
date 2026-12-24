package main

import (
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
)

// server-d2-7: which addresses of an app's ICE candidates the server will send STUN checks to.
func TestRemoteICEAllowed(t *testing.T) {
	for _, c := range []struct {
		ip   string
		want bool
	}{
		// refused: this machine, nowhere, link-local, multicast
		{"127.0.0.1", false}, {"127.1.2.3", false}, {"::1", false}, {"::ffff:127.0.0.1", false},
		{"0.0.0.0", false}, {"::", false}, {"::ffff:0.0.0.0", false},
		{"169.254.169.254", false}, {"::ffff:169.254.1.1", false}, {"fe80::1", false},
		{"224.0.0.251", false}, {"239.255.255.250", false}, {"ff02::fb", false}, {"ff05::1", false}, {"::ffff:224.0.0.1", false},
		// kept: private LAN ranges, CGNAT, unique-local, public, mapped
		{"10.0.0.5", true}, {"172.16.4.9", true}, {"192.168.1.20", true}, {"100.64.0.7", true},
		{"fd12:3456::1", true}, {"2001:db8::7", true}, {"203.0.113.9", true}, {"::ffff:192.168.0.2", true}, {"8.8.8.8", true},
	} {
		ip := net.ParseIP(c.ip)
		if ip == nil {
			t.Fatalf("bad address %s", c.ip)
		}
		if got := remoteICEAllowed(ip); got != c.want {
			t.Errorf("%s: allowed %v, want %v", c.ip, got, c.want)
		}
		if b := ip.To4(); b != nil && remoteICEAllowed(b) != c.want { // pion hands the filter the 4-byte form too
			t.Errorf("%s (4 bytes): allowed %v, want %v", c.ip, !c.want, c.want)
		}
	}
	iceAllowLoopback = true
	defer func() { iceAllowLoopback = false }()
	if !remoteICEAllowed(net.ParseIP("127.0.0.1")) || remoteICEAllowed(net.ParseIP("169.254.1.1")) {
		t.Error("the test switch lets loopback through and nothing else")
	}
}

// The filter is on the server's own PeerConnections: candidates given to one are kept or dropped by it.
func TestServerPeerDropsOddCandidates(t *testing.T) {
	s, _ := newTestServer(t, nil)
	api, err := s.buildAPI("", false)
	if err != nil {
		t.Fatal(err)
	}
	remote, err := webrtc.NewAPI().NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer remote.Close()
	if _, err := remote.CreateDataChannel("x", nil); err != nil {
		t.Fatal(err)
	}
	offer, _ := remote.CreateOffer(nil)
	pc, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	if err := pc.SetRemoteDescription(offer); err != nil {
		t.Fatal(err)
	}
	ans, _ := pc.CreateAnswer(nil)
	if err := pc.SetLocalDescription(ans); err != nil {
		t.Fatal(err)
	}
	addrs := []string{"127.0.0.1", "169.254.7.7", "224.0.0.9", "0.0.0.0", "192.168.77.20", "10.77.0.3", "somewhere.local", "evil.example.com"}
	for i, a := range addrs {
		c := fmt.Sprintf("candidate:%d 1 udp 2130706431 %s %d typ host", i+1, a, 50000+i)
		_ = pc.AddICECandidate(webrtc.ICECandidateInit{Candidate: c})
	}
	var got []string
	for i := 0; i < 40; i++ {
		got = got[:0]
		for _, st := range pc.GetStats() {
			if rc, ok := st.(webrtc.ICECandidateStats); ok && rc.Type == webrtc.StatsTypeRemoteCandidate {
				got = append(got, rc.IP)
			}
		}
		if len(got) >= 2 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	got = got[:0]
	for _, st := range pc.GetStats() {
		if rc, ok := st.(webrtc.ICECandidateStats); ok && rc.Type == webrtc.StatsTypeRemoteCandidate {
			got = append(got, rc.IP)
		}
	}
	if len(got) != 2 || !strings.Contains(strings.Join(got, " "), "192.168.77.20") || !strings.Contains(strings.Join(got, " "), "10.77.0.3") {
		t.Fatalf("remote candidates kept: %v, want the two LAN ones only", got)
	}
}
