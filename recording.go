package main

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtp"
	"github.com/zaf/g711"
)

type recordStore struct {
	dir      string
	failures atomic.Uint64
	mu       sync.Mutex
	stopping chan struct{}
	wg       sync.WaitGroup
}

func newRecordStore(dir string) (*recordStore, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	return &recordStore{dir: dir, stopping: make(chan struct{})}, nil
}

func (s *recordStore) errors() uint64 {
	if s == nil {
		return 0
	}
	return s.failures.Load()
}

func (s *recordStore) stop() {
	s.mu.Lock()
	close(s.stopping)
	s.mu.Unlock()
	s.wg.Wait()
}

type recordInfo struct {
	ID       string    `json:"id"`
	Started  time.Time `json:"started"`
	From     string    `json:"from"`
	To       string    `json:"to"`
	Duration int64     `json:"duration_ms"`
	Packets  [2]int    `json:"packets"`
	Dropped  uint64    `json:"dropped"`
}

type recording struct {
	recordInfo
	frames chan audioFrame
	drops  atomic.Uint64
}

type audioFrame struct {
	at          time.Time
	channel     int
	stamp, ssrc uint32
	format      byte
	data        []byte
}

func (s *recordStore) start(from, to string) *recording {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-s.stopping:
		return nil
	default:
	}
	now := time.Now()
	id := fmt.Sprintf("%d-%s", now.UnixMilli(), rand.Text())
	r := &recording{recordInfo: recordInfo{ID: id, From: from, To: to, Started: now}, frames: make(chan audioFrame, 256)}
	s.wg.Go(func() {
		if err := s.write(r); err != nil {
			s.failures.Add(1)
			log.Printf("recording %s: %v", id, err)
		}
	})
	return r
}

// Never let slow storage hold up the RTP relay. Unmarshal points into
// the relay's reusable read buffer, so only enqueue an owned copy.
func (r *recording) push(channel int, p *rtp.Packet, now time.Time) {
	f := audioFrame{now, channel, p.Timestamp, p.SSRC, p.PayloadType, slices.Clone(p.Payload)}
	select {
	case r.frames <- f:
	default:
		r.drops.Add(1)
	}
}

func (s *recordStore) write(r *recording) error {
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return err
	}
	defer root.Close()
	tmp := r.ID + ".part"
	file, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	w := &stereoWriter{out: file}
	err = w.stream(r, s.stopping)
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := root.Rename(tmp, r.ID+".wav"); err != nil {
		return err
	}
	// Publish metadata last. Readers only see complete, closed WAV files.
	data, err := json.Marshal(r.recordInfo)
	if err == nil {
		err = root.WriteFile(tmp, data, 0600)
	}
	if err == nil {
		err = root.Rename(tmp, r.ID+".json")
	}
	if err != nil {
		_ = root.Remove(r.ID + ".wav")
	}
	return err
}

const sampleRate = 8000
const frameSize = 4 // PCM16 stereo

func wavHeader(samples int) []byte {
	b := make([]byte, 44)
	copy(b, "RIFF")
	copy(b[8:], "WAVEfmt ")
	copy(b[36:], "data")
	put := binary.LittleEndian
	put.PutUint32(b[4:], uint32(36+samples*frameSize))
	put.PutUint32(b[16:], 16)
	put.PutUint16(b[20:], 1)
	put.PutUint16(b[22:], 2)
	put.PutUint32(b[24:], sampleRate)
	put.PutUint32(b[28:], sampleRate*frameSize)
	put.PutUint16(b[32:], frameSize)
	put.PutUint16(b[34:], 16)
	put.PutUint32(b[40:], uint32(samples*frameSize))
	return b
}

type rtpClock struct {
	initialized bool
	ssrc, stamp uint32
	pos         int
}

// Each sender has an independent clock. Anchor it on first arrival, use
// signed RTP differences across wraparound, and re-anchor on a restart.
func (c *rtpClock) position(f audioFrame, arrival int) int {
	pos := c.pos + int(int32(f.stamp-c.stamp))
	if !c.initialized || c.ssrc != f.ssrc || pos > arrival+sampleRate/2 || pos < arrival-sampleRate/2 {
		pos = arrival
	}
	*c = rtpClock{true, f.ssrc, f.stamp, pos}
	return pos
}

type stereoWriter struct {
	out       io.WriteSeeker
	clocks    [2]rtpClock
	base, end int
	buf       [2 * sampleRate * frameSize]byte
}

func (w *stereoWriter) flush(n int) error {
	if _, err := w.out.Write(w.buf[:n*frameSize]); err != nil {
		return err
	}
	left := copy(w.buf[:], w.buf[n*frameSize:])
	clear(w.buf[left:])
	w.base += n
	return nil
}

// Keep the last second editable for reordered packets. Missing samples stay
// zero. Only wall-clock time can advance the file by more than one window.
func (w *stereoWriter) stream(r *recording, stopping <-chan struct{}) error {
	if _, err := w.out.Write(wavHeader(0)); err != nil {
		return err
	}
	for {
		var f audioFrame
		var ok bool
		select {
		case f, ok = <-r.frames:
		case <-stopping:
			// On process shutdown, drain only the already queued frames.
			for n := len(r.frames); n > 0; n-- {
				if err := w.append(r, <-r.frames); err != nil {
					return err
				}
			}
		}
		if !ok {
			break
		}
		if err := w.append(r, f); err != nil {
			return err
		}
	}
	w.end = max(w.end, int(time.Since(r.Started)/(time.Second/sampleRate)))
	for w.base < w.end {
		if err := w.flush(min(sampleRate, w.end-w.base)); err != nil {
			return err
		}
	}
	r.Duration = int64(w.end) * 1000 / sampleRate
	r.Dropped += r.drops.Load()
	if _, err := w.out.Seek(0, io.SeekStart); err != nil {
		return err
	}
	_, err := w.out.Write(wavHeader(w.end))
	return err
}

func (w *stereoWriter) append(r *recording, f audioFrame) error {
	arrival := int(f.at.Sub(r.Started) / (time.Second / sampleRate))
	pos := w.clocks[f.channel].position(f, arrival)
	if pos < w.base {
		r.Dropped++
		return nil
	}
	for pos+len(f.data) > w.base+len(w.buf)/frameSize {
		if err := w.flush(sampleRate); err != nil {
			return err
		}
	}
	decode := g711.DecodeUlawFrame
	if f.format == 8 {
		decode = g711.DecodeAlawFrame
	}
	for i, sample := range f.data {
		offset := (pos-w.base+i)*frameSize + f.channel*2
		binary.LittleEndian.PutUint16(w.buf[offset:], uint16(decode(sample)))
	}
	w.end = max(w.end, pos+len(f.data))
	r.Packets[f.channel]++
	return nil
}

var recordingID = regexp.MustCompile(`^[0-9]{13}-[A-Z2-7]{26,64}$`)

func (s *recordStore) list(w http.ResponseWriter, req *http.Request) {
	rows := []recordInfo{}
	if s != nil {
		entries, err := os.ReadDir(s.dir)
		if err != nil {
			http.Error(w, "Cannot list recordings", 500)
			return
		}
		for _, entry := range slices.Backward(entries) {
			id, ok := strings.CutSuffix(entry.Name(), ".json")
			if !ok || !recordingID.MatchString(id) || !entry.Type().IsRegular() {
				continue
			}
			file, err := os.OpenInRoot(s.dir, entry.Name())
			if err != nil {
				continue
			}
			var info recordInfo
			err = json.NewDecoder(io.LimitReader(file, 4096)).Decode(&info)
			file.Close()
			if err == nil && info.ID == id {
				rows = append(rows, info)
				if len(rows) == 50 {
					break
				}
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(rows)
}

func (s *recordStore) download(w http.ResponseWriter, req *http.Request) {
	id := req.PathValue("id")
	if s == nil || !recordingID.MatchString(id) {
		http.NotFound(w, req)
		return
	}
	file, err := os.OpenInRoot(s.dir, id+".wav")
	if err != nil {
		http.NotFound(w, req)
		return
	}
	defer file.Close()
	fi, err := file.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		http.NotFound(w, req)
		return
	}
	w.Header().Set("Content-Type", "audio/wav")
	http.ServeContent(w, req, fi.Name(), fi.ModTime(), file)
}
