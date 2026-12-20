package wifi

import (
	"bytes"
	"crypto/aes"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"sync/atomic"
)

// The chip encrypts, but this firmware leaves it to the host to agree on the
// keys with the access point: the handshakes of WPA2 (IEEE 802.11, 12.7) in
// EAPOL-Key frames.
const (
	etherEAPOL = 0x888e

	// offsets in an EAPOL-Key frame, after the Ethernet header
	keyInfo     = 5
	keyReplay   = 9
	keyNonce    = 17
	keySequence = 65
	keyMIC      = 81
	keyDataSize = 97
	keyData     = 99

	// flags in keyInfo
	infoVersion   = 2 // HMAC-SHA1 and AES
	infoPairwise  = 1 << 3
	infoAck       = 1 << 7
	infoMIC       = 1 << 8
	infoSecure    = 1 << 9
	infoEncrypted = 1 << 12
)

// pairwiseMaster returns the key that a passphrase stands for.
func pairwiseMaster(ssid, passphrase string) ([]byte, error) {
	if len(passphrase) == 64 {
		key, err := hex.DecodeString(passphrase)
		if err != nil {
			err = errors.New("wifi: a key of 64 characters has to be hexadecimal")
		}
		return key, err
	}
	return pbkdf2.Key(sha1.New, passphrase, []byte(ssid), 4096, 32)
}

// supplicant is our side of the handshakes with the access points of a
// network. Only the goroutine of Device.authenticate uses it.
type supplicant struct {
	master  []byte
	mac     []byte
	element []byte // the RSN element we joined with

	ap     []byte
	theirs []byte // random numbers for this handshake
	ours   [32]byte
	keys   [48]byte // to sign messages, to encrypt keys, to encrypt data
	replay uint64
	done   bool
	group  []byte

	// waiting is set from our first answer until the access point proves
	// that it has the same master key. It only does if it accepts ours.
	waiting atomic.Bool
}

// key is the firmware's variable wsec_key.
type key struct {
	Index, Size uint32
	Data        [32]byte
	_           [18]uint32
	Algorithm   uint32
	Flags       uint32
	_           [3]uint32
	Started     uint32
	_           uint32
	Sequence    [6]byte // received last: bytes 2-5, then 0-1
	_           [10]byte
	Address     [6]byte
	_           [2]byte
}

// rsnElement tells the access point what we chose: AES, with a passphrase.
func rsnElement(ciphers uint32) []byte {
	group := byte(4)
	if ciphers&2 != 0 {
		group = 2 // TKIP, as there are old devices in the network
	}
	return []byte{48, 20, 1, 0, 0, 0xf, 0xac, group, 1, 0, 0, 0xf, 0xac, 4, 1, 0, 0, 0xf, 0xac, 2, 0, 0}
}

// handle takes a frame from the access point. It returns the answer, if there
// is one, and the keys to use once that is sent.
func (s *supplicant) handle(frame []byte) (answer []byte, keys []key) {
	be := binary.BigEndian
	if len(frame) < 14+keyData {
		return nil, nil
	}
	m := frame[14:]
	size, dataSize := 4+int(be.Uint16(m[2:])), int(be.Uint16(m[keyDataSize:]))
	info := be.Uint16(m[keyInfo:])
	if m[1] != 3 || m[4] != 2 || size > len(m) || size < keyData+dataSize ||
		info&7 != infoVersion || info&infoAck == 0 {
		return nil, nil
	}
	m = m[:size]
	nonce, data := m[keyNonce:][:32], m[keyData:][:dataSize]

	if info&infoMIC == 0 { // message 1 of 4: the start
		if info&infoPairwise == 0 {
			return nil, nil
		}
		if s.done || s.ap == nil {
			rand.Read(s.ours[:])
		}
		s.ap, s.theirs = bytes.Clone(frame[6:12]), bytes.Clone(nonce)
		s.done, s.replay = false, 0
		s.derive()
		s.waiting.Store(true)
		return s.answer(m, infoPairwise, s.ours[:], s.element), nil
	}

	replay := be.Uint64(m[keyReplay:])
	if s.ap == nil || replay <= s.replay || !hmac.Equal(s.sign(m), m[keyMIC:][:16]) {
		return nil, nil
	}
	if info&infoEncrypted != 0 {
		if data = unwrap(s.keys[16:32], data); data == nil {
			return nil, nil
		}
	}
	if info&infoPairwise == 0 { // message 1 of 2: new group key
		if !s.done {
			return nil, nil
		}
		s.replay = replay
		return s.answer(m, infoSecure, nil, nil), s.groupKey(data, m[keySequence:])
	}
	if !bytes.Equal(nonce, s.theirs) {
		return nil, nil
	}
	s.replay = replay
	s.waiting.Store(false)
	if !s.done { // message 3 of 4; it may come again, but a key is set once
		s.done = true
		k := key{Size: 16, Algorithm: 4, Address: [6]byte(s.ap)}
		copy(k.Data[:], s.keys[32:])
		keys = append(append(keys, k), s.groupKey(data, m[keySequence:])...)
	}
	return s.answer(m, infoPairwise|infoSecure, nil, nil), keys
}

// derive computes the keys for this connection.
func (s *supplicant) derive() {
	text := []byte("Pairwise key expansion\x00")
	for _, p := range [][2][]byte{{s.ap, s.mac}, {s.theirs, s.ours[:]}} {
		if bytes.Compare(p[0], p[1]) > 0 {
			p[0], p[1] = p[1], p[0]
		}
		text = append(append(text, p[0]...), p[1]...)
	}
	var keys []byte
	for i := range byte(3) {
		h := hmac.New(sha1.New, s.master)
		h.Write(append(text, i))
		keys = h.Sum(keys)
	}
	copy(s.keys[:], keys)
}

// sign returns the signature (MIC) of an EAPOL-Key frame.
func (s *supplicant) sign(m []byte) []byte {
	h := hmac.New(sha1.New, s.keys[:16])
	h.Write(m[:keyMIC])
	h.Write(make([]byte, 16))
	h.Write(m[keyDataSize:])
	return h.Sum(nil)[:16]
}

// answer builds the answer to message m.
func (s *supplicant) answer(m []byte, info uint16, nonce, data []byte) []byte {
	be := binary.BigEndian
	b := append(append([]byte{}, s.ap...), s.mac...)
	b = append(be.AppendUint16(b, etherEAPOL), make([]byte, keyData)...)
	a := b[14:]
	a[0], a[1], a[4] = 1, 3, 2
	be.PutUint16(a[2:], uint16(keyData-4+len(data)))
	be.PutUint16(a[keyInfo:], infoVersion|infoMIC|info)
	copy(a[keyReplay:], m[keyReplay:][:8])
	copy(a[keyNonce:], nonce)
	be.PutUint16(a[keyDataSize:], uint16(len(data)))
	b = append(b, data...)
	copy(b[14+keyMIC:], s.sign(b[14:]))
	return b
}

// groupKey finds the key for broadcasts in the data of a message.
func (s *supplicant) groupKey(data, sequence []byte) []key {
	for e := data; len(e) >= 2 && len(e) >= 2+int(e[1]); e = e[2+int(e[1]):] {
		body := e[2:][:e[1]]
		if e[0] != 0xdd || !bytes.HasPrefix(body, []byte{0, 0xf, 0xac, 1}) || len(body) < 6+16 || len(body) > 6+32 {
			continue
		}
		secret := body[6:]
		if bytes.Equal(secret, s.group) {
			return nil // in use already
		}
		s.group = bytes.Clone(secret)
		k := key{Index: uint32(body[4] & 3), Size: uint32(len(secret)), Algorithm: 4, Flags: 2, Started: 1}
		if len(secret) == 32 {
			k.Algorithm = 2 // TKIP
		}
		copy(k.Data[:], secret)
		copy(k.Sequence[:], sequence[2:6])
		copy(k.Sequence[4:], sequence[:2])
		return []key{k}
	}
	return nil
}

// unwrap decrypts keys (RFC 3394), or returns nil if they are damaged.
func unwrap(secret, data []byte) []byte {
	n := len(data)/8 - 1
	if n < 1 || len(data)%8 != 0 {
		return nil
	}
	c, err := aes.NewCipher(secret)
	if err != nil {
		return nil
	}
	var b [16]byte
	a, out := b[:8], bytes.Clone(data[8:])
	copy(a, data)
	for t := 6 * n; t > 0; t-- {
		r := out[(t-1)%n*8:][:8]
		binary.BigEndian.PutUint64(a, binary.BigEndian.Uint64(a)^uint64(t))
		copy(b[8:], r)
		c.Decrypt(b[:], b[:])
		copy(r, b[8:])
	}
	if binary.BigEndian.Uint64(a) != 0xa6a6a6a6a6a6a6a6 {
		return nil
	}
	return out
}

// authenticate answers the access point, when joining and later when it
// changes the keys.
func (d *Device) authenticate() {
	for {
		var frame []byte
		select {
		case <-d.dead:
			return
		case frame = <-d.eapol:
		}
		s := d.supplicant.Load()
		if s == nil {
			continue
		}
		answer, keys := s.handle(frame)
		if answer == nil {
			continue
		}
		err := d.send(dataChannel, reserved, answer)
		for _, k := range keys {
			err = errors.Join(err, d.setVar("wsec_key", k))
		}
		if len(keys) == 0 && err == nil {
			continue
		}
		e := event{kind: evKeys}
		if err != nil {
			e.status = 1
		} else {
			d.command(cmdAuthorize, true, s.ap)
		}
		d.handle(e)
	}
}
