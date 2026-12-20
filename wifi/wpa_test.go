package wifi

import (
	"bytes"
	"crypto/aes"
	"crypto/hmac"
	"encoding/binary"
	"encoding/hex"
	"testing"
)

// accessPoint is the other side of the handshake.
type accessPoint struct {
	supplicant // has the same keys
	joined     bool
}

var (
	apMAC    = []byte{2, 0, 0, 0, 0, 4}
	groupKey = []byte("0123456789abcdef")
)

func newAccessPoint(ssid, passphrase string) accessPoint {
	master, _ := pairwiseMaster(ssid, passphrase)
	return accessPoint{supplicant: supplicant{master: master, mac: apMAC, ap: mac, theirs: make([]byte, 32)}}
}

// message builds a frame from the access point.
func (a *accessPoint) message(info uint16, nonce, data []byte) []byte {
	a.replay++
	m := make([]byte, keyData)
	binary.BigEndian.PutUint64(m[keyReplay:], a.replay)
	f := a.supplicant.answer(m, info, nonce, data)
	copy(f[14+keySequence:], "\x01\x02\x03\x04\x05\x06")
	copy(f[14+keyMIC:], a.sign(f[14:]))
	return f
}

func (a *accessPoint) start() []byte {
	copy(a.ours[:], "random numbers of the access poi")
	f := a.message(infoPairwise|infoAck, a.ours[:], nil)
	binary.BigEndian.PutUint16(f[14+keyInfo:], infoVersion|infoPairwise|infoAck) // not signed
	return f
}

func (a *accessPoint) keyMessage(info uint16, secret []byte) []byte {
	data := append(rsnElement(4), 0xdd, byte(6+len(secret)), 0, 0xf, 0xac, 1, 1, 0)
	data = append(append(data, secret...), 0xdd, 0) // padded to whole blocks
	data = append(data, make([]byte, -len(data)&7)...)
	return a.message(info|infoAck|infoSecure|infoEncrypted, a.ours[:], wrap(a.keys[16:32], data))
}

// handle takes messages 2 and 4 and returns message 3.
func (a *accessPoint) handle(f []byte) []byte {
	m := f[14:]
	if !a.joined && binary.BigEndian.Uint16(m[keyInfo:])&infoSecure == 0 {
		a.theirs = bytes.Clone(m[keyNonce:][:32])
		a.derive()
		if !hmac.Equal(a.sign(m), m[keyMIC:][:16]) || !bytes.Equal(m[keyData:], rsnElement(4)) {
			return nil
		}
		return a.keyMessage(infoPairwise, groupKey)
	}
	a.joined = hmac.Equal(a.sign(m), m[keyMIC:][:16])
	return nil
}

func wrap(secret, data []byte) []byte {
	c, _ := aes.NewCipher(secret)
	n := len(data) / 8
	b := append(bytes.Repeat([]byte{0xa6}, 8), make([]byte, 8)...)
	out := bytes.Clone(data)
	for t := 1; t <= 6*n; t++ {
		r := out[(t-1)%n*8:][:8]
		copy(b[8:], r)
		c.Encrypt(b, b)
		binary.BigEndian.PutUint64(b, binary.BigEndian.Uint64(b)^uint64(t))
		copy(r, b[8:])
	}
	return append(b[:8], out...)
}

func unhex(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}

func TestPairwiseMaster(t *testing.T) {
	const want = "f42c6fc52df0ebef9ebb4b90b38a5f902e83fe1b135a70e23aed762e9710a12e" // IEEE 802.11, J.4.2
	for _, passphrase := range []string{"password", want} {
		if got, err := pairwiseMaster("IEEE", passphrase); err != nil || hex.EncodeToString(got) != want {
			t.Errorf("%s: %x, %v", passphrase, got, err)
		}
	}
	if _, err := pairwiseMaster("IEEE", want[:63]+"g"); err == nil {
		t.Error("accepted a key that is not hexadecimal")
	}
}

func TestUnwrap(t *testing.T) {
	secret, data := unhex("000102030405060708090a0b0c0d0e0f"), unhex("00112233445566778899aabbccddeeff")
	wrapped := unhex("1fa68b0a8112b447aef34bd8fb5a7b829d3e862371d2cfe5") // RFC 3394, 4.1
	if got := unwrap(secret, wrapped); !bytes.Equal(got, data) {
		t.Errorf("%x", got)
	}
	wrapped[3] ^= 1
	for n := range len(wrapped) + 1 {
		if unwrap(secret, wrapped[:n]) != nil {
			t.Errorf("accepted %d bytes of damaged keys", n)
		}
	}
}

func TestHandshake(t *testing.T) {
	master, _ := pairwiseMaster("home", passphrase)
	s := &supplicant{master: master, mac: mac, element: rsnElement(4)}
	ap := newAccessPoint("home", passphrase)

	second, keys := s.handle(ap.start())
	if second == nil || keys != nil || !s.waiting.Load() {
		t.Fatal("no answer to message 1")
	}
	third := ap.handle(second)
	if third == nil {
		t.Fatal("message 2 is wrong")
	}
	fourth, keys := s.handle(third)
	if ap.handle(fourth); !ap.joined || len(keys) != 2 || s.waiting.Load() {
		t.Fatalf("message 4 is wrong, %d keys", len(keys))
	}
	if binary.Size(keys[0]) != 164 {
		t.Errorf("the key takes %d bytes", binary.Size(keys[0]))
	}
	if k := keys[0]; !bytes.Equal(k.Data[:16], ap.keys[32:]) || k.Address != [6]byte(apMAC) || k.Algorithm != 4 || k.Index != 0 {
		t.Errorf("%+v", k)
	}
	if k := keys[1]; !bytes.Equal(k.Data[:16], groupKey) || k.Address != [6]byte{} || k.Index != 1 || k.Sequence != [6]byte{3, 4, 5, 6, 1, 2} {
		t.Errorf("%+v", k)
	}

	if a, _ := s.handle(third); a != nil {
		t.Error("answered a replayed message")
	}
	if a, keys := s.handle(ap.keyMessage(infoPairwise, groupKey)); a == nil || keys != nil {
		t.Error("message 3 again: no answer, or keys set twice")
	}
	if a, keys := s.handle(ap.keyMessage(0, []byte("another group key"[:16]))); a == nil || len(keys) != 1 {
		t.Error("the group key did not change")
	}
	forged := ap.keyMessage(0, groupKey)
	forged[20] ^= 1
	if a, keys := s.handle(forged); a != nil || keys != nil {
		t.Error("accepted a forged message")
	}
	for n := range third { // nor may anything short or odd cause a panic
		s.handle(third[:n])
		odd := bytes.Clone(ap.start())
		odd[n%len(odd)] ^= 0xff
		s.handle(odd)
	}
}
