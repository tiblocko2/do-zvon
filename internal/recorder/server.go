package recorder

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/pion/rtp"
	"github.com/zaf/g711"
)

type recordStore struct{ dir string }

func New(dir, token string) (http.Handler, error) {
	if len(token) < 32 {
		return nil, errors.New("set DO_ZVON_RECORDER_TOKEN to at least 32 characters")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	s := &recordStore{dir}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /recordings", s.list)
	mux.HandleFunc("GET /recordings/{id}", s.download)
	mux.HandleFunc("GET /stream", s.receive)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte("Bearer "+token), []byte(r.Header.Get("Authorization"))) != 1 {
			w.WriteHeader(401)
			return
		}
		mux.ServeHTTP(w, r)
	}), nil
}

type Info struct {
	ID       string    `json:"id"`
	Started  time.Time `json:"started"`
	From     string    `json:"from"`
	To       string    `json:"to"`
	Third    string    `json:"third,omitempty"`
	Duration int64     `json:"duration_ms"`
	Packets  [2]int    `json:"packets"`
	Dropped  uint64    `json:"dropped"`
}

type audioFrame struct {
	at          time.Time
	channel     int
	stamp, ssrc uint32
	format      byte
	data        []byte
}

var number = regexp.MustCompile(`^[0-9]{2,12}$`)

func (s *recordStore) receive(w http.ResponseWriter, req *http.Request) {
	conn, err := websocket.Accept(w, req, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(4096)
	ctx, cancel := context.WithTimeout(req.Context(), 5*time.Hour)
	defer cancel()
	var start Start
	if wsjson.Read(ctx, conn, &start) != nil || !number.MatchString(start.From) || !number.MatchString(start.To) || start.Started.IsZero() {
		return
	}
	if start.Third != "" && !number.MatchString(start.Third) {
		return
	}
	r := &Info{ID: fmt.Sprintf("%d-%s", time.Now().UnixMilli(), rand.Text()), Started: start.Started, From: start.From, To: start.To, Third: start.Third}
	if err = s.write(ctx, conn, r); err != nil {
		log.Printf("recording %s: %v", r.ID, err)
		return
	}
	_ = wsjson.Write(ctx, conn, r.ID)
}

func (s *recordStore) write(ctx context.Context, conn *websocket.Conn, r *Info) error {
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
	err = w.stream(ctx, conn, r)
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
	data, err := json.Marshal(r)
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
// zero. Bound gaps by the stream age with room for connection setup time.
func (w *stereoWriter) stream(ctx context.Context, conn *websocket.Conn, r *Info) error {
	start := time.Now()
	validElapsed := func(d time.Duration) bool {
		return d >= 0 && d <= 5*time.Hour && d <= time.Since(start)+10*time.Second
	}
	if _, err := w.out.Write(wavHeader(0)); err != nil {
		return err
	}
	for {
		kind, data, err := conn.Read(ctx)
		if err != nil {
			return err
		}
		if kind == websocket.MessageText {
			var end End
			if json.Unmarshal(data, &end) != nil || !validElapsed(end.Elapsed) {
				return errors.New("invalid end")
			}
			r.Dropped += end.Dropped
			w.end = max(w.end, int(end.Elapsed/(time.Second/sampleRate)))
			break
		}
		var p rtp.Packet
		if len(data) < 10 || data[0] > 1 || p.Unmarshal(data[9:]) != nil || p.Version != 2 || (p.PayloadType != 0 && p.PayloadType != 8) || len(p.Payload) == 0 {
			return errors.New("bad RTP")
		}
		elapsed := time.Duration(binary.BigEndian.Uint64(data[1:]))
		if !validElapsed(elapsed) {
			return errors.New("invalid RTP time")
		}
		f := audioFrame{r.Started.Add(elapsed), int(data[0]), p.Timestamp, p.SSRC, p.PayloadType, p.Payload}
		if err := w.append(r, f); err != nil {
			return err
		}
	}
	for w.base < w.end {
		if err := w.flush(min(sampleRate, w.end-w.base)); err != nil {
			return err
		}
	}
	r.Duration = int64(w.end) * 1000 / sampleRate

	if _, err := w.out.Seek(0, io.SeekStart); err != nil {
		return err
	}
	_, err := w.out.Write(wavHeader(w.end))
	return err
}

func (w *stereoWriter) append(r *Info, f audioFrame) error {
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

func ValidID(id string) bool { return recordingID.MatchString(id) }

func (s *recordStore) list(w http.ResponseWriter, req *http.Request) {
	rows := []Info{}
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
			var info Info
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
