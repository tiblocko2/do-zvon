package main

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/pion/sdp/v3"
)

// Only the static, mono G.711 formats can cross this bridge without transcoding.
type audio struct {
	endpoint netip.AddrPort
	formats  []string
}

func parseAudio(body []byte) (audio, bool) {
	var d sdp.SessionDescription
	if len(body) == 0 || len(body) > 16384 || d.Unmarshal(body) != nil || len(d.MediaDescriptions) != 1 || d.EncryptionKey != nil {
		return audio{}, false
	}
	m := d.MediaDescriptions[0]
	name := m.MediaName
	if name.Media != "audio" || strings.Join(name.Protos, "/") != "RTP/AVP" || name.Port.Value < 1 || name.Port.Value > 65535 || name.Port.Range != nil || m.EncryptionKey != nil {
		return audio{}, false
	}
	c := m.ConnectionInformation
	if c == nil {
		c = d.ConnectionInformation
	}
	if c == nil || c.NetworkType != "IN" || c.AddressType != "IP4" || c.Address == nil {
		return audio{}, false
	}
	ip, err := netip.ParseAddr(c.Address.Address)
	if err != nil || !ip.Is4() || ip.IsUnspecified() || ip.IsMulticast() || ip.String() == "255.255.255.255" {
		return audio{}, false
	}
	for _, attrs := range [][]sdp.Attribute{d.Attributes, m.Attributes} {
		for _, a := range attrs {
			switch strings.ToLower(a.Key) {
			case "inactive", "sendonly", "recvonly", "crypto", "fingerprint", "ice-ufrag", "ice-pwd", "rtcp-mux-only":
				return audio{}, false
			case "rtpmap":
				fields := strings.Fields(strings.ToUpper(a.Value))
				if len(fields) != 2 {
					return audio{}, false
				}
				codec := strings.TrimSuffix(fields[1], "/1")
				if fields[0] == "0" && codec != "PCMU/8000" || fields[0] == "8" && codec != "PCMA/8000" {
					return audio{}, false
				}
			}
		}
	}
	a := audio{endpoint: netip.AddrPortFrom(ip, uint16(name.Port.Value))}
	for _, pt := range name.Formats {
		if (pt == "0" || pt == "8") && !slices.Contains(a.formats, pt) {
			a.formats = append(a.formats, pt)
		}
	}
	return a, len(a.formats) > 0
}

// Generate fresh SDP for each leg. Peer addresses and extensions stay local.
func (a audio) describe(ip netip.Addr, port uint16) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "v=0\r\no=- %d 1 IN IP4 %s\r\ns=do-zvon\r\nc=IN IP4 %s\r\nt=0 0\r\nm=audio %d RTP/AVP %s\r\n",
		time.Now().UnixNano(), ip, ip, port, strings.Join(a.formats, " "))
	for _, pt := range a.formats {
		if pt == "0" {
			b.WriteString("a=rtpmap:0 PCMU/8000\r\n")
		} else {
			b.WriteString("a=rtpmap:8 PCMA/8000\r\n")
		}
	}
	b.WriteString("a=sendrecv\r\n")
	return []byte(b.String())
}
