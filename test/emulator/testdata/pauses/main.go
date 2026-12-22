//go:build tamago

// Pauses measures how long the garbage collector waits for the other cores to
// stop while they do the work that drivers and services do. It needs an emulator
// with -icount, whose clock counts instructions, 1 ns each.
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math/big"
	"net"
	"runtime"
	"runtime/metrics"
	"slices"
	"time"

	_ "github.com/jeonghyeon-net/go-raspi5/board"
	"github.com/jeonghyeon-net/go-raspi5/disk"
	"github.com/jeonghyeon-net/go-raspi5/sd"
)

const during = 300 * time.Millisecond

var (
	card *disk.FS
	keep []byte
	big1 = make([]byte, 1<<20)
)

func main() {
	c, err := sd.Open()
	if err != nil {
		log.Fatal(err)
	}
	if card, err = disk.Open(c); err != nil {
		log.Fatal(err)
	}
	send, err := encrypted()
	if err != nil {
		log.Fatal(err)
	}
	for _, load := range []struct {
		name  string
		limit time.Duration // for the median
		work  func() error
	}{
		{"nothing", 50 * time.Microsecond, func() error { time.Sleep(time.Millisecond); return nil }},
		{"loop", 50 * time.Microsecond, func() error { spin(); return nil }},
		{"allocate", 150 * time.Microsecond, func() error { keep = make([]byte, 8<<20); return nil }},
		{"hash", 500 * time.Microsecond, func() error { sha256.Sum256(big1); return nil }},
		{"tls", 100 * time.Microsecond, send},
		{"write", 50 * time.Microsecond, func() error { return card.WriteFile("file", big1, 0) }},
		{"read", 50 * time.Microsecond, func() error { _, err := fs.ReadFile(card, "file"); return err }},
	} {
		median, most, err := pauses(load.work)
		if err != nil {
			log.Fatal(load.name, ": ", err)
		}
		fmt.Printf("%-9s %6.0f µs, 95 %% within %6.0f µs\n", load.name, median*1e6, most*1e6)
		if median > load.limit.Seconds() {
			log.Fatal("too long")
		}
	}
	fmt.Println("pauses ok")
}

//go:noinline
func spin() (n uint32) {
	for i := range uint32(1 << 24) {
		n += i * i
	}
	return n
}

// pauses returns how long the garbage collector waited for all cores to stop,
// at the median and at the 95th percentile, while two goroutines did work.
func pauses(work func() error) (median, most float64, err error) {
	sample := []metrics.Sample{{Name: "/sched/pauses/stopping/gc:seconds"}}
	metrics.Read(sample)
	before := slices.Clone(sample[0].Value.Float64Histogram().Counts)
	end := time.Now().Add(during)
	done := make(chan error, 2)
	for range cap(done) {
		go func() {
			var err error
			for err == nil && time.Now().Before(end) {
				err = work()
			}
			done <- err
		}()
	}
	for time.Now().Before(end) {
		runtime.GC()
		time.Sleep(time.Millisecond)
	}
	for range cap(done) {
		err = errors.Join(err, <-done)
	}
	metrics.Read(sample)
	h, all := sample[0].Value.Float64Histogram(), uint64(0)
	for i := range before {
		before[i] = h.Counts[i] - before[i]
		all += before[i]
	}
	at := func(share float64) float64 {
		n := uint64(0)
		for i := range before {
			if n += before[i]; float64(n) >= share*float64(all) {
				return h.Buckets[i+1]
			}
		}
		return 0
	}
	return at(0.5), at(0.95), err
}

// encrypted returns a function that sends big1 through a TLS connection.
func encrypted() (func() error, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		return nil, err
	}
	config := &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}, InsecureSkipVerify: true}
	return func() error {
		a, b := net.Pipe()
		go func() {
			s := tls.Server(a, config)
			s.Write(big1)
			s.Close()
		}()
		_, err := io.Copy(io.Discard, tls.Client(b, config))
		return err
	}, nil
}
