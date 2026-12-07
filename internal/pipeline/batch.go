package pipeline

import (
	"context"
	"sync"
)

// ScrapeBatch runs every request in reqs concurrently and calls onResult once per request as each one finishes.
//
// The scheduler bounds the real work, so every request starts at once. Calls to onResult are serialized, so the
// callback never runs concurrently with itself. One failure does not stop the others. Once ctx is cancelled, a
// request that fails reports ctx.Err(). ScrapeBatch returns after every request has been reported.
func (p *Pipeline) ScrapeBatch(ctx context.Context, reqs []Request, onResult func(index int, res *Result, err error)) {
	var (
		wg       sync.WaitGroup
		callback sync.Mutex
	)
	for i, req := range reqs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := p.Scrape(ctx, req)
			if err != nil && ctx.Err() != nil {
				err = ctx.Err()
			}
			callback.Lock()
			defer callback.Unlock()
			onResult(i, res, err)
		}()
	}
	wg.Wait()
}
