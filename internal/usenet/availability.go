package usenet

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/javi11/nntppool/v5"
)

// CheckAvailable requires a matching STAT reply for every selected article.
// Validate the whole sweep before sending anything. The first failure cancels
// dispatch and the remaining workers drain their own pending replies.
func (p *Provider) CheckAvailable(ctx context.Context, ids []string) error {
	if len(ids) == 0 || len(ids) > maxSegments {
		return ErrInvalidNZB
	}
	for _, id := range ids {
		if !validMessageID(id) {
			return ErrInvalidNZB
		}
	}
	p.mu.Lock()
	p.statSweeps++
	if p.hint != nil {
		p.hint.yield()
	}
	if p.warming != nil {
		p.warming(errWindowPaused)
	}
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.statSweeps--
		p.mu.Unlock()
	}()
	if _, ok := ctx.Deadline(); !ok {
		var stop context.CancelFunc
		ctx, stop = context.WithTimeout(ctx, AdmissionTimeout)
		defer stop()
	}
	sweep, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var next atomic.Int64
	var workers sync.WaitGroup
	for range min(len(ids), p.maintenanceSlots()*statPipelineDepth) {
		workers.Go(func() {
			for sweep.Err() == nil {
				i := next.Add(1) - 1
				if i >= int64(len(ids)) {
					return
				}
				if err := p.statArticle(sweep, ids[i]); err != nil {
					cancel(err)
					return
				}
			}
		})
	}
	workers.Wait()
	err := context.Cause(sweep)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

var errStatUnconfirmed = errors.New("NNTP article availability unconfirmed")

// nntppool v5.0.2 ExistsMany accepts all 2xx/3xx codes and supplies the
// requested ID if the response omits it. Use the same pool's raw command
// API to require a positive 223 and the actual echoed message ID.
func (p *Provider) statArticle(ctx context.Context, id string) error {
	if err := p.lifetime.Err(); err != nil {
		return err
	}
	reply := <-p.maintenance.Send(ctx, nntppool.SendReq{
		Payload: []byte("STAT <" + id + ">\r\n"),
		Lane:    nntppool.LaneBackground,
	})
	if err := ctx.Err(); err != nil {
		return err
	}
	if reply.Err != nil {
		if confirmedMissingArticle(reply.Err) {
			return reject(reasonArticleMissing, ErrUnsupported)
		}
		return probeError(reply.Err, reject(reasonArticleUnconfirmed, errStatUnconfirmed))
	}
	fields := strings.SplitN(reply.Status, " ", 4)
	if fields[0] == "430" || fields[0] == "423" {
		return reject(reasonArticleMissing, ErrUnsupported)
	}
	if len(fields) < 3 || fields[0] != "223" || fields[2] != "<"+id+">" {
		code, _ := strconv.Atoi(fields[0]) // An unrecognized status carries no evidence.
		return probeStatus(code, reject(reasonArticleUnconfirmed, errStatUnconfirmed))
	}
	if _, err := strconv.ParseUint(fields[1], 10, 64); err != nil {
		return providerFailure{reject(reasonArticleUnconfirmed, errStatUnconfirmed), ErrProviderOther}
	}
	return nil
}
