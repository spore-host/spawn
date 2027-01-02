package main

import (
	"context"
	"log"
	"sync"
	"time"

	"github.com/spore-host/calque/pkg/calquefootprint"
)

// The account-idle sweep's reads, made at once (spawn#1839).
//
// Each due scope is re-checked after its claim by reading every activity
// signal again (accountVerdict): spawn's in each judged region and each
// enabled region, and calque's footprint in every enabled region. Read one
// region after another, that was about 170 calls a re-check in an account
// with 17 enabled regions of which 8 are judged, whatever the scope held: a
// run that judged 8 regions took 10m39s of the invocation's 900 s, about
// 50 s a region. Those reads are now made region by region at once, at most
// readConcurrency at a time, and what each says is applied in the order it
// always was, so a verdict is the same, in the same words and order.
//
// Only reads. Every write (an observation, a claim, a heartbeat, a release,
// a finish) and every delete is made where it was, one after another, and
// the plans run as before; nothing read at once writes anything shared but
// its own slot of a slice, which is read after every read has returned.

// readConcurrency bounds the sweep's reads in flight at once, each one
// region's: 17 regions are read in three rounds. Eight, not every region at
// once, because a region's pool-worker read lists every live instance there,
// and the Lambda has 256 MB. A test sets it to 1 to read one region after
// another, as the sweep did before.
var readConcurrency = 8

// eachRead calls read(i) for each i in [0, n), at most readConcurrency at
// once, and returns when every call has returned. read writes only what is
// its own (i's slot). It never skips a call: a read the context has ended
// (the invocation's deadline) fails, each with its own region, and a read
// not made would say nothing, which the verdict takes for idle.
func eachRead(n int, read func(i int)) {
	sem := make(chan struct{}, readConcurrency)
	var wg sync.WaitGroup
	for i := range n {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			read(i)
		})
	}
	wg.Wait()
}

// calqueOptions is how the sweep reads calque's footprint: in every region
// enabled in the account, at most readConcurrency reads at a time
// (spawn#1839). calque makes those reads at once itself (calque#290), into
// the footprint it would make reading one region after another.
func calqueOptions(account string, regions []string) calquefootprint.Options {
	return calquefootprint.Options{Account: account, Regions: regions, AllRegions: true, ConcurrentRegions: readConcurrency}
}

// logMargin logs how long the account's sweep has run, since began, and
// how much of the invocation is left, by its context's deadline (spawn#1839):
// one line as calque's scope is judged, as every scope has been, at the
// start of each due scope's turn, and when the sweep ends. The self-hosted
// reaper's removal, on the global scope's turn, needs 140 s of it. remaining
// is none for a context with no deadline.
func logMargin(ctx context.Context, acct account, phase string, began time.Time) {
	left := "none"
	if dl, ok := ctx.Deadline(); ok {
		left = time.Until(dl).Round(time.Second).String()
	}
	log.Printf("account-idle: account=%s margin phase=%s elapsed=%s remaining=%s", acct.accountID, phase, time.Since(began).Round(time.Second), left)
}
