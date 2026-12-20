//go:build tamago

// UART: a serial port on GPIO 14 (TX, pin 8) and GPIO 15 (RX, pin 10). It
// first talks to itself inside the chip, then to what you connect.
package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/uart"
)

func main() {
	port, err := uart.Open(0, 115200)
	if err != nil {
		log.Fatal(err)
	}
	port.Loopback(true)
	for _, baud := range []int{115200, 3_000_000} {
		if err := port.SetBaud(baud); err != nil {
			log.Fatal(err)
		}
		sent, got := make([]byte, baud/50), make([]byte, baud/50) // 0.2 seconds
		for i := range sent {
			sent[i] = byte(i * i >> 8)
		}
		port.SetReadDeadline(time.Now().Add(time.Second))
		start := time.Now()
		go port.Write(sent)
		if _, err := io.ReadFull(port, got); err != nil || !bytes.Equal(got, sent) {
			log.Fatalf("loopback at %d baud: %v", baud, err)
		}
		fmt.Printf("loopback at %d baud: %d bytes in %v\n", baud, len(got), time.Since(start))
	}

	port.Loopback(false)
	port.SetBaud(115200)
	fmt.Fprint(port, "Hello from Go. What is your name?\r\n")
	port.SetReadDeadline(time.Now().Add(2 * time.Second))
	switch name, err := bufio.NewReader(port).ReadString('\n'); {
	case err == nil:
		fmt.Printf("received %q\n", name)
	case errors.Is(err, os.ErrDeadlineExceeded):
		fmt.Println("nobody answered")
	default:
		log.Fatal(err)
	}
	if err := port.Close(); err != nil {
		log.Fatal(err)
	}
	fmt.Println("uart ok")
}
