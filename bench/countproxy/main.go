// Command countproxy forwards TCP connections to one target and counts the
// bytes in each direction. The benchmarks put it in front of each Postgres
// server so every tool's traffic is measured the same way, at the socket.
// On SIGINT or SIGTERM it prints the totals and exits.
package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:5490", "address to accept on")
	target := flag.String("target", "127.0.0.1:5432", "address to forward to")
	flag.Parse()

	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatal(err)
	}
	var toTarget, fromTarget, conns atomic.Int64
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			conns.Add(1)
			go func() {
				defer c.Close()
				t, err := net.Dial("tcp", *target)
				if err != nil {
					log.Print(err)
					return
				}
				defer t.Close()
				done := make(chan struct{})
				go func() {
					io.Copy(counter{t, &toTarget}, c)
					t.(*net.TCPConn).CloseWrite()
					close(done)
				}()
				io.Copy(counter{c, &fromTarget}, t)
				c.(*net.TCPConn).CloseWrite()
				<-done
			}()
		}
	}()
	// Ready line for scripts that wait on it.
	fmt.Println("listening", *listen, "->", *target)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
	ln.Close()
	fmt.Printf("bytes_to_target=%d bytes_from_target=%d connections=%d\n", toTarget.Load(), fromTarget.Load(), conns.Load())
}

// counter counts bytes as they are written, so totals are current even
// while a connection is still open.
type counter struct {
	w io.Writer
	n *atomic.Int64
}

func (c counter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n.Add(int64(n))
	return n, err
}
