// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && test

package workload

import (
	"io"
	"net"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/network"
)

func envInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return v
	}
	return def
}

// Heavy returns a single opt-in case for measuring tracer parity under load. It
// runs many concurrent TCP connections (each with many small sends and
// receives), UDP exchanges, sendfile transfers and refused/reset connects, all
// with exact oracle expectations where known. Its size is set with
// PARITY_HEAVY_WORKERS, PARITY_HEAVY_CONNS, PARITY_HEAVY_MSGS and
// PARITY_HEAVY_SIZE.
func Heavy() []Case {
	return []Case{{"heavy_mixed", heavyMixed}}
}

func heavyMixed(tb testing.TB, rec *Recorder) {
	workers := envInt("PARITY_HEAVY_WORKERS", 16)
	conns := envInt("PARITY_HEAVY_CONNS", 40)
	msgs := envInt("PARITY_HEAVY_MSGS", 200)
	size := envInt("PARITY_HEAVY_SIZE", 512)
	ip := "127.0.0.1"
	requireLoopback(tb, ip)

	// server: read msgs*size bytes in size-sized reads, reply with size bytes,
	// then wait for the client's EOF before closing
	req := msgs * size
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	require.NoError(tb, err)
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(60 * time.Second))
				buf := make([]byte, size)
				got := 0
				for got < req {
					n, err := c.Read(buf)
					if err != nil {
						return
					}
					got += n
				}
				if _, err := c.Write(payload(size)); err != nil {
					return
				}
				waitEOF(c)
			}()
		}
	}()
	rec.UsePorts(addrPort(ln.Addr()).Port())

	var wg sync.WaitGroup
	errs := make(chan error, workers*4)
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			msg, resp := payload(size), make([]byte, size)
			for i := range conns {
				c, err := net.DialTimeout("tcp", ln.Addr().String(), ioTimeout)
				if err != nil {
					errs <- err
					return
				}
				_ = c.SetDeadline(time.Now().Add(60 * time.Second))
				for range msgs {
					if _, err := c.Write(msg); err != nil {
						errs <- err
						c.Close()
						return
					}
				}
				if _, err := io.ReadFull(c, resp); err != nil {
					errs <- err
					c.Close()
					return
				}
				rec.ExpectPair(network.TCP, addrPort(c.LocalAddr()), addrPort(c.RemoteAddr()), tcpBytes(req, size), tcpBytes(size, req))
				c.Close()

				// sprinkle in the other connection kinds
				switch {
				case i%10 == 3:
					udpExchange(tb, rec, ip, w%2 == 0, 20, 256)
				case i%10 == 6:
					tcpRefused(tb, rec, ip)
				case i%10 == 8 && w%4 == 0:
					tcpSendfile(tb, rec, ip, 64<<10)
				case i%10 == 9 && w%4 == 1:
					tcpReset(tb, rec, ip)
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(tb, err)
	}
}
