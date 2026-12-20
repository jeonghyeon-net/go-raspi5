package network

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"net"
	"time"
)

// ntpTime asks the NTP server behind conn for the time (RFC 4330).
func ntpTime(conn net.Conn, timeout time.Duration) (time.Time, error) {
	var req, resp [48]byte
	req[0] = 4<<3 | 3     // version 4, client
	rand.Read(req[40:48]) // transmit timestamp: any number, the answer repeats it
	sent := time.Now()
	conn.SetDeadline(sent.Add(timeout))
	if _, err := conn.Write(req[:]); err != nil {
		return time.Time{}, err
	}
	for {
		n, err := conn.Read(resp[:])
		if err != nil {
			return time.Time{}, err
		}
		if n == len(resp) && [8]byte(resp[24:32]) == [8]byte(req[40:48]) {
			break
		}
	}
	trip := time.Since(sent)
	sec, frac := binary.BigEndian.Uint32(resp[40:]), binary.BigEndian.Uint32(resp[44:])
	if resp[0]&7 != 4 || resp[0]>>6 == 3 || resp[1] == 0 || sec == 0 {
		return time.Time{}, errors.New("the server does not know the time")
	}
	// Seconds since 1900, modulo 2³²: the int32 covers 1968 to 2104.
	t := time.Date(2036, 2, 7, 6, 28, 16, 0, time.UTC).Add(time.Duration(int32(sec)) * time.Second)
	return t.Add(time.Duration(uint64(frac)*1e9>>32) + trip/2), nil
}
