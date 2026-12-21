package recorder

import "time"

// Each stream carries a JSON Start, binary frames (channel byte, big-endian
// nanoseconds since Start, original RTP datagram), then JSON End. The server
// acknowledges only after publishing the WAV and metadata.
type Start struct {
	From, To string
	Started  time.Time
}
type End struct {
	Elapsed time.Duration
	Dropped uint64
}
