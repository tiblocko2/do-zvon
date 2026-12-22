package recorder

import "time"

// Each stream carries a JSON Start, binary frames (channel byte, big-endian
// nanoseconds since Start, original RTP datagram), then JSON End. The server
// acknowledges only after publishing the WAV and metadata.
type Start struct {
	From    string    `json:"from"`
	To      string    `json:"to"`
	Third   string    `json:"third,omitempty"`
	Started time.Time `json:"started"`
}
type End struct {
	Elapsed time.Duration
	Dropped uint64
}
