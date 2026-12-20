// Package audio sends sound to Bluetooth headphones and speakers, and receives
// what a phone or a computer plays. It uses Bluetooth Classic:
//
//	a, err := bluetooth.Open(bluetooth.Config{})
//	p, err := audio.NewPlayer(a.Classic(classic.MemKeys{}))
//	found, err := p.Find(5 * time.Second)
//	out, err := p.Connect(found[0].Addr)
//	for {
//		fill(block)
//		err = out.Write(block)
//	}
//
// Samples are like those of package i2s: left and right in turn, of full scale 32
// bits. An adapter is either a Player or a Receiver. The codec is SBC, which every
// device has. Bluetooth adds a delay of 0.1 to 0.3 seconds, most of it in the
// headphones, so it suits listening but not playing an instrument.
package audio

import (
	"io"
	"sync/atomic"
	"time"

	"tinygo.org/x/bluetooth/classic"
	"tinygo.org/x/bluetooth/classic/a2dp"
	"tinygo.org/x/bluetooth/classic/avdtp"
	"tinygo.org/x/bluetooth/classic/avrcp"
	"tinygo.org/x/bluetooth/classic/hcihost"
	"tinygo.org/x/bluetooth/classic/sbc"
)

// Rate is the number of frames a second that an Output takes.
const Rate = 44100

// lead is how far ahead of time packets leave, so that the radio may be late.
const lead = 50 * time.Millisecond

// maxFrames is how many SBC frames a packet can have.
const maxFrames = 15

// Player connects to headphones and speakers.
type Player struct{ src *a2dp.Source }

// NewPlayer starts h, whose Init must not have been called.
func NewPlayer(h *hcihost.Host) (*Player, error) {
	p := &Player{a2dp.NewSource(h)}
	return p, h.Init()
}

// Find looks for headphones and speakers for about d. They show up while they
// are in pairing mode.
func (p *Player) Find(d time.Duration) ([]classic.Device, error) { return p.src.Speakers(d) }

// Connect connects to the device at addr, and pairs with it the first time.
func (p *Player) Connect(addr classic.Addr) (*Output, error) {
	st, err := p.src.Connect(addr)
	if err != nil {
		return nil, err
	}
	cfg := st.Config.Codec(a2dp.MaxBitpool)
	enc, err := sbc.NewEncoder(cfg)
	if err != nil {
		st.Close()
		return nil, err
	}
	return &Output{p: p, st: st, enc: enc,
		frame: make([]int16, 0, 2*cfg.FrameSamples()),
		size:  min(st.MediaRoom()/cfg.FrameLen(), maxFrames) * cfg.FrameLen(),
		one:   make([]byte, cfg.FrameLen())}, nil
}

// Output is the sound of connected headphones. One goroutine may write.
type Output struct {
	p      *Player
	st     *avdtp.Stream
	enc    *sbc.Encoder
	frame  []int16 // not encoded yet
	one    []byte  // an encoded frame
	packet []byte  // encoded frames, not sent yet
	size   int     // of a full packet
	sent   int64   // samples per channel
	start  time.Time
}

// Write encodes and sends pcm, of any even length, and waits as long as it is
// much ahead of time.
func (o *Output) Write(pcm []int32) error {
	for _, v := range pcm {
		o.frame = append(o.frame, int16(v>>16))
		if len(o.frame) < cap(o.frame) {
			continue
		}
		if _, err := o.enc.Encode(o.frame, o.one); err != nil {
			return err
		}
		o.frame, o.packet = o.frame[:0], append(o.packet, o.one...)
		if len(o.packet) == o.size {
			if err := o.send(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (o *Output) send() error {
	at := time.Duration(o.sent/Rate)*time.Second + time.Duration(o.sent%Rate)*time.Second/Rate
	if now := time.Now(); now.After(o.start.Add(at)) { // the first one, or after a pause
		o.start = now.Add(lead - at)
	}
	time.Sleep(time.Until(o.start.Add(at - lead)))
	n := len(o.packet) / len(o.one)
	err := o.st.Send(o.packet, n, uint32(o.sent))
	o.sent += int64(n * cap(o.frame) / 2)
	o.packet = o.packet[:0]
	return err
}

// SetVolume sets the volume of the headphones, 0 to 127. Not all have one.
func (o *Output) SetVolume(v byte) error {
	// a2dp opens the remote control in the background after it connected. If we
	// opened another one at the same moment, the device would close one of them.
	for end := time.Now().Add(2 * time.Second); o.p.src.RC.Session(o.st.Link()) == nil && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
	_, err := o.p.src.SetVolume(o.st, v)
	return err
}

// Close ends the stream and the connection.
func (o *Output) Close() error {
	err := o.st.Close()
	if e := o.st.Link().Conn().Close(); err == nil {
		err = e
	}
	return err
}

// Receive makes h, whose Init must not have been called, a speaker that others
// find, pair with and play to. It runs play in a goroutine of its own whenever
// one starts to play, and applies the volume set there. Set h.Pairable to choose who may pair.
func Receive(h *hcihost.Host, play func(*Input)) error {
	sink := a2dp.NewSink(h)
	volume := new(atomic.Uint32) // phones leave it to the speaker, computers often do not
	volume.Store(avrcp.MaxVolume)
	sink.RC.SetVolume(avrcp.MaxVolume)
	sink.OnVolume = func(v byte) { volume.Store(uint32(v)) }
	sink.OnStream = func(st *avdtp.Stream) {
		play(&Input{volume: volume, From: st.Link().Conn().Addr, Rate: st.Config.Codec(a2dp.MaxBitpool).SampleRate,
			st: st, dec: sbc.NewDecoder(), frame: make([]int16, 2*128)})
	}
	h.Discoverable = true
	return h.Init()
}

// Input is what another device plays.
type Input struct {
	From classic.Addr
	Rate int // 44100 or 48000 frames a second, by the other device's clock

	st     *avdtp.Stream
	dec    *sbc.Decoder
	frame  []int16
	pcm    []int32 // decoded, not read yet
	seq    uint16
	synced bool
	lost   atomic.Uint64
	volume *atomic.Uint32
}

// Read waits for sound and copies it to pcm. It returns io.EOF when the other
// device stops; the next time it plays is a new Input.
func (in *Input) Read(pcm []int32) (int, error) {
	for len(in.pcm) == 0 {
		if !in.st.Streaming() {
			return 0, io.EOF
		}
		m, err := in.st.Read(200 * time.Millisecond)
		if err != nil {
			continue // nothing came; Streaming tells if it is the end
		}
		if in.synced {
			in.lost.Add(uint64(m.Seq - in.seq - 1))
		}
		in.seq, in.synced = m.Seq, true
		in.decode(m.Frames)
	}
	n := copy(pcm, in.pcm)
	in.pcm = in.pcm[n:]
	return n, nil
}

// decode appends the frames in b, up to a damaged one, to in.pcm.
func (in *Input) decode(b []byte) {
	in.pcm = in.pcm[:0]
	for len(b) > 0 {
		cfg, n, err := in.dec.Decode(b, in.frame)
		if err != nil {
			return
		}
		b = b[n:]
		ch := cfg.Channels()
		v := float64(in.volume.Load()) / avrcp.MaxVolume
		gain := v * v * v * (1 << 16) // sounds even to the ear
		for i := range cfg.FrameSamples() {
			in.pcm = append(in.pcm, int32(float64(in.frame[i*ch])*gain), int32(float64(in.frame[i*ch+ch-1])*gain))
		}
	}
}

// Lost returns how many packets did not arrive, or were read too late.
func (in *Input) Lost() uint64 { return in.lost.Load() }
