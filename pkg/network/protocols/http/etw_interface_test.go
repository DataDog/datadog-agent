// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build windows && npm

package http

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/netip"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	//"unsafe"

	nethttp "net/http"

	"github.com/DataDog/datadog-agent/pkg/ebpf/ebpftest"
	"github.com/DataDog/datadog-agent/pkg/network/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"golang.org/x/sys/windows"
)

type testDef struct {
	name         string
	site         string
	addr         string
	port         uint16
	path         string
	code         uint16
	maxpath      int64
	pathTrucated bool
	count        uint64
}

var itersArg = flag.Uint64("iters", 10000, "set the number of iterations for the flood test")

func setupTests() []testDef {

	td := []testDef{
		{
			name: "Test default site ipv4 flood",
			site: "Default Web Site",
			addr: "127.0.0.1",
			port: 80,
			path: "/",
			code: 200,
			/*
				note: you can really only do one test at this volume. Or, if you want to do more than one test,
				you need to space them out at two minute intervals.
				Since we're doing localhost, and the connections drop into TIME_WAIT when the request is complete,
				then the host runs out of usable tcp 4-tuples to use.  Don't do more than one "flood" test, or
				if it's necessary, leave a cooldown in between tests.
			*/
			count: *itersArg,
		},
		{
			name:  "Test default site ipv4",
			site:  "Default Web Site",
			addr:  "127.0.0.1",
			port:  80,
			path:  "/",
			code:  200,
			count: 1,
		},
		{
			name:  "Test default site ipv4 bad path",
			site:  "Default Web Site",
			addr:  "127.0.0.1",
			port:  80,
			path:  "/foo",
			code:  404,
			count: 1,
		},
		{
			name:  "Test site1 ipv4",
			site:  "TestSite1",
			addr:  "127.0.0.1",
			port:  8081,
			path:  "/",
			code:  200,
			count: 1,
		},
		{
			name:  "Test site2 ipv4",
			site:  "TestSite2",
			addr:  "127.0.0.1",
			port:  8082,
			path:  "/",
			code:  200,
			count: 1,
		},
		{
			name:  "Test default site ipv6",
			site:  "Default Web Site",
			addr:  "::1",
			port:  80,
			path:  "/",
			code:  200,
			count: 1,
		},
		{
			name:  "Test default site ipv6 bad path",
			site:  "Default Web Site",
			addr:  "::1",
			port:  80,
			path:  "/foo",
			code:  404,
			count: 1,
		},
		{
			name:  "Test site1 ipv6",
			site:  "TestSite1",
			addr:  "::1",
			port:  8081,
			path:  "/",
			code:  200,
			count: 1,
		},
		{
			name:  "Test site2 ipv6",
			site:  "TestSite2",
			addr:  "::1",
			port:  8082,
			path:  "/",
			code:  200,
			count: 1,
		},
		{
			name:    "Test path limit one short",
			site:    "Default Web Site",
			addr:    "127.0.0.1",
			port:    80,
			path:    "/eightch",
			maxpath: 10,
			code:    404,
			count:   1,
		},
		{
			name:         "Test path limit at boundary",
			site:         "Default Web Site",
			addr:         "127.0.0.1",
			port:         80,
			path:         "/ninechar",
			pathTrucated: true,
			maxpath:      10,
			code:         404,
			count:        1,
		},
		{
			name:         "Test path limit one over",
			site:         "Default Web Site",
			addr:         "127.0.0.1",
			port:         80,
			path:         "/tencharac",
			pathTrucated: true,
			maxpath:      10,
			code:         404,
			count:        1,
		},
	}
	return td
}

const (
	etwTransactionIdleTimeout = 60 * time.Second
	etwWarmupPath             = "/etw2079"
)

// collectETWTransactions bounds the wait for missing events. Only relevant
// transactions reset the idle timer, so unrelated traffic cannot hide a stall.
func collectETWTransactions(data <-chan []WinHttpTransaction, count uint64) ([]WinHttpTransaction, error) {
	var txns []WinHttpTransaction
	timer := time.NewTimer(etwTransactionIdleTimeout)
	defer timer.Stop()
	for uint64(len(txns)) < count {
		select {
		case trans, ok := <-data:
			if !ok {
				return txns, fmt.Errorf("ETW transaction channel closed: received %d of %d expected", len(txns), count)
			}
			before := len(txns)
			for _, tx := range trans {
				if tx.AppPool == "<<unnamed>>" {
					continue
				}
				var hostaddr netip.Addr
				if tx.Txn.Tup.Family == windows.AF_INET {
					hostaddr = netip.AddrFrom4([4]byte(tx.Txn.Tup.LocalAddr[:4]))
				} else if tx.Txn.Tup.Family == windows.AF_INET6 {
					hostaddr = netip.AddrFrom16(tx.Txn.Tup.LocalAddr)
				}
				if hostaddr.IsLoopback() {
					txns = append(txns, tx)
				}
			}
			if len(txns) > before {
				timer.Reset(etwTransactionIdleTimeout)
			}
		case <-timer.C:
			return txns, fmt.Errorf("timed out waiting for ETW transactions: received %d of %d expected", len(txns), count)
		}
	}
	return txns, nil
}

func TestCollectETWTransactions(t *testing.T) {
	transaction := WinHttpTransaction{AppPool: "DefaultAppPool"}
	transaction.Txn.Tup.Family = windows.AF_INET
	transaction.Txn.Tup.LocalAddr[0] = 127
	transaction.Txn.Tup.LocalAddr[3] = 1

	t.Run("missing event", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			data := make(chan []WinHttpTransaction, 1)
			data <- []WinHttpTransaction{transaction}
			start := time.Now()
			txns, err := collectETWTransactions(data, 2)
			require.ErrorContains(t, err, "received 1 of 2 expected")
			require.Len(t, txns, 1)
			require.Equal(t, etwTransactionIdleTimeout, time.Since(start))
		})
	})
	t.Run("closed channel", func(t *testing.T) {
		data := make(chan []WinHttpTransaction)
		close(data)
		_, err := collectETWTransactions(data, 1)
		require.ErrorContains(t, err, "channel closed")
	})
	t.Run("progress resets timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			data := make(chan []WinHttpTransaction)
			go func() {
				for range 3 {
					<-time.After(etwTransactionIdleTimeout / 2)
					data <- []WinHttpTransaction{transaction}
				}
			}()
			txns, err := collectETWTransactions(data, 3)
			require.NoError(t, err)
			require.Len(t, txns, 3)
		})
	})
	t.Run("unrelated traffic does not reset timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			data := make(chan []WinHttpTransaction)
			stop := make(chan struct{})
			go func() {
				for {
					select {
					case <-stop:
						return
					case <-time.After(etwTransactionIdleTimeout / 4):
					}
					select {
					case data <- []WinHttpTransaction{{AppPool: "<<unnamed>>"}}:
					case <-stop:
						return
					}
				}
			}()
			defer close(stop)
			start := time.Now()
			_, err := collectETWTransactions(data, 1)
			require.ErrorContains(t, err, "received 0 of 1 expected")
			require.Equal(t, etwTransactionIdleTimeout, time.Since(start))
		})
	})
}

func executeRequestForTest(t *testing.T, etw *EtwInterface, test testDef) ([]WinHttpTransaction, map[int]int, error) {
	var txns []WinHttpTransaction
	var receiveErr error
	responsecount := make(map[int]int)
	var maplock sync.Mutex
	var wg sync.WaitGroup
	client := &nethttp.Client{Timeout: 10 * time.Second}
	defer client.CloseIdleConnections()

	wg.Add(1)
	go func() {
		defer wg.Done()
		txns, receiveErr = collectETWTransactions(etw.DataChannel, test.count)
	}()

	remoteAddr := netip.MustParseAddr(test.addr)
	var urlstr string
	if remoteAddr.Is4() {
		urlstr = fmt.Sprintf("http://%s:%d%s", test.addr, test.port, test.path)
	} else {
		urlstr = fmt.Sprintf("http://[%s]:%d%s", test.addr, test.port, test.path)
	}
	for i := uint64(0); i < test.count; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := client.Get(urlstr)
			if err != nil {
				t.Errorf("HTTP request failed: %v", err)
				return
			}

			// in the flood test, we will get a bunch of errors since we actually
			// exceed IIS' capacity to handle the load.  But that's OK.  Just
			// track how many successes & errors so we can match to the transactions
			// returned below.
			code := resp.StatusCode
			maplock.Lock()
			if v, ok := responsecount[code]; ok {
				responsecount[code] = v + 1
			} else {
				responsecount[code] = 1
			}
			maplock.Unlock()
			if err := resp.Body.Close(); err != nil {
				t.Errorf("closing HTTP response: %v", err)
			}
		}()
	}

	wg.Wait()
	assert.Equal(t, test.count, uint64(len(txns)))
	return txns, responsecount, receiveErr

}

// waitForETWReady generates traffic on quiet IIS hosts and consumes warmup
// transactions before the first assertion. Every phase has a finite budget.
func waitForETWReady(etw *EtwInterface) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client := &nethttp.Client{Timeout: 2 * time.Second}
	defer client.CloseIdleConnections()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			req, err := nethttp.NewRequestWithContext(ctx, nethttp.MethodGet, "http://127.0.0.1:80"+etwWarmupPath, nil)
			if err != nil {
				return
			}
			if resp, err := client.Do(req); err == nil {
				_ = resp.Body.Close()
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(500 * time.Millisecond):
			}
		}
	}()
	defer func() {
		cancel()
		<-done
	}()

ready:
	for {
		select {
		case <-etw.ETWReady():
			break ready
		case _, ok := <-etw.DataChannel:
			if !ok {
				return errors.New("ETW transaction channel closed during warmup")
			}
		case <-ctx.Done():
			return fmt.Errorf("ETW provider did not become ready: %w", ctx.Err())
		}
	}
	cancel()
	<-done

	return drainETWWarmupTransactions(etw.DataChannel)
}

func drainETWWarmupTransactions(data <-chan []WinHttpTransaction) error {
	idle := time.NewTimer(5 * time.Second)
	defer idle.Stop()
	deadline := time.NewTimer(15 * time.Second)
	defer deadline.Stop()
	var pathBuffer [len(etwWarmupPath) + 1]byte
	for {
		select {
		case transactions, ok := <-data:
			if !ok {
				return errors.New("ETW transaction channel closed while draining warmup")
			}
			// ETW includes host-wide traffic. Only our warmup path should
			// extend the drain; a busy host need not become completely quiet.
			for _, transaction := range transactions {
				path, fullPath := computePath(pathBuffer[:], transaction.RequestFragment)
				if fullPath && string(path) == etwWarmupPath {
					idle.Reset(5 * time.Second)
					break
				}
			}
		case <-idle.C:
			return nil
		case <-deadline.C:
			return errors.New("ETW warmup transactions did not drain")
		}
	}
}

func TestDrainETWWarmupTransactions(t *testing.T) {
	warmup := WinHttpTransaction{RequestFragment: []byte(" " + etwWarmupPath + " ")}
	tests := []struct {
		name         string
		transactions []WinHttpTransaction
		batches      int
		elapsed      time.Duration
		wantError    bool
	}{
		{
			name: "background traffic does not extend drain",
			transactions: []WinHttpTransaction{
				{RequestFragment: []byte(" / ")},
				{RequestFragment: []byte(" " + etwWarmupPath + "-other ")},
				{RequestFragment: []byte(" " + etwWarmupPath)},
			},
			batches: 10,
			elapsed: 5 * time.Second,
		},
		{
			name:         "warmup traffic extends drain",
			transactions: []WinHttpTransaction{warmup},
			batches:      2,
			elapsed:      11 * time.Second,
		},
		{
			name:         "warmup never settles",
			transactions: []WinHttpTransaction{warmup},
			batches:      10,
			elapsed:      15 * time.Second,
			wantError:    true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				data := make(chan []WinHttpTransaction)
				stop := make(chan struct{})
				go func() {
					for range test.batches {
						select {
						case <-stop:
							return
						case <-time.After(3 * time.Second):
						}
						select {
						case data <- test.transactions:
						case <-stop:
							return
						}
					}
				}()
				defer close(stop)
				start := time.Now()
				err := drainETWWarmupTransactions(data)
				if test.wantError {
					require.ErrorContains(t, err, "warmup transactions did not drain")
				} else {
					require.NoError(t, err)
				}
				require.Equal(t, test.elapsed, time.Since(start))
			})
		})
	}
	t.Run("closed channel", func(t *testing.T) {
		data := make(chan []WinHttpTransaction)
		close(data)
		require.ErrorContains(t, drainETWWarmupTransactions(data), "channel closed")
	})
}

func TestEtwTransactions(t *testing.T) {
	ebpftest.LogLevel(t, "info")
	cfg := config.New()
	cfg.EnableHTTPMonitoring = true
	cfg.EnableNativeTLSMonitoring = true

	etw, err := NewEtwInterface(cfg)
	require.NoError(t, err)
	etw.SetCapturedProtocols(true, true)

	etw.StartReadingHttpFlows()
	t.Cleanup(func() {
		// Keep the unbuffered poller send unblocked even after a failed subtest.
		drained := make(chan struct{})
		go func() {
			defer close(drained)
			for range etw.DataChannel {
			}
		}()
		etw.Close()
		<-drained
	})

	// Wait for the ETW provider to start producing events before firing the real
	// test requests. Issuing requests before the provider is live causes their
	// events to be missed, which previously hung the whole suite (WINA-2079).
	require.NoError(t, waitForETWReady(etw))

	for _, test := range setupTests() {

		if !t.Run(test.name, func(t *testing.T) {

			// this overrides the setting in etw_http_service.go to allow our max unrecovered connections to be
			// large enough to handle the flood
			if test.count > completedHttpTxMaxCount {
				completedHttpTxMaxCount = test.count + 1
			}
			var expectedMax uint16

			if test.maxpath == 0 {
				expectedMax = uint16(cfg.HTTPMaxRequestFragment)
				etw.SetMaxRequestBytes(uint64(cfg.HTTPMaxRequestFragment))
			} else {
				expectedMax = uint16(test.maxpath)
				etw.SetMaxRequestBytes(uint64(test.maxpath))
			}
			t.Logf("Running %d iterations", test.count)
			txns, responsecount, err := executeRequestForTest(t, etw, test)
			require.NoError(t, err)

			failed := false
			assert.Equal(t, test.count, uint64(len(txns)))
			for idx, tx := range txns {
				assert.Equal(t, uint16(expectedMax), tx.Txn.MaxRequestFragment)
				tgtbuf := make([]byte, cfg.HTTPMaxRequestFragment)
				outbuf, fullpath := computePath(tgtbuf, tx.RequestFragment)
				pathAsString := string(outbuf)

				if test.pathTrucated {
					assert.Equal(t, int(test.maxpath-1), len(pathAsString))
					assert.Equal(t, test.path[:test.maxpath-1], pathAsString)
					assert.False(t, fullpath, "expecting fullpath to not be set")
				} else {
					assert.Equal(t, test.path, pathAsString, "unexpected path")
					assert.True(t, fullpath, "expecting fullpath to be set")
				}

				expectedAddr := netip.MustParseAddr(test.addr)
				var hostaddr netip.Addr

				if expectedAddr.Is4() {
					assert.Equal(t, windows.AF_INET, int(tx.Txn.Tup.Family), "unexpected address family")
					hostaddr = netip.AddrFrom4([4]byte(tx.Txn.Tup.LocalAddr[:4]))
				} else if expectedAddr.Is6() {
					assert.Equal(t, windows.AF_INET6, int(tx.Txn.Tup.Family), "unexpected address family")
					hostaddr = netip.AddrFrom16(tx.Txn.Tup.LocalAddr)
				} else {
					assert.FailNow(t, "Unexpected address family")
				}

				if !assert.Equal(t, expectedAddr, hostaddr) {
					failed = true
				}
				if !assert.Equal(t, test.port, tx.Txn.Tup.LocalPort, "unexpected port %d", idx) {
					failed = true
				}
				if !assert.Equal(t, MethodGet, Method(tx.Txn.RequestMethod), "unexpected request method %d", idx) {
					failed = true
				}

				// in the flood test, we will get a bunch of errors since we actually
				// exceed IIS' capacity to handle the load.  But that's OK.  Just
				// track how many successes & errors so we can match to the transactions
				// Only check the site and app pool for 200s, as in the error cases we don't seem
				// to get that informatoin.

				if tx.Txn.ResponseStatusCode == 200 {
					if !assert.Equal(t, test.site, tx.SiteName, "unexpected site %d", idx) {
						failed = true
					}

					if !assert.Equal(t, "DefaultAppPool", tx.AppPool, "unexpectedd App Pool %d", idx) {
						failed = true
					}
					if failed {
						break
					}
				}
				// by decrementing this, we're looking to see that our notifications had
				// the same number of transactions for each http response.
				responsecount[int(tx.Txn.ResponseStatusCode)]--

			}
			for k, v := range responsecount {
				assert.Equal(t, 0, v, "Unexpected response code %d", k)
			}

		}) {
			return
		}
	}
}
