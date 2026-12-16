package usenet

import (
	"container/list"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/javi11/nntppool/v5"
)

const (
	MaxArticleBytes            = 4 << 20
	DefaultProviderConnections = 4
	minProviderConnections     = 2
	maxProviderConnections     = 8
	statPipelineDepth          = 16
)

// Article describes one verified yEnc span. Data is shared and read-only.
// Size counts decoded bytes in the entire file. Begin is zero-based, Part
// is one-based and Total is zero when the poster omitted the part count.
type Article struct {
	Data        []byte
	Size, Begin int64
	Part, Total int
}

// Provider owns separate lazy NNTP pools and a small FIFO of decoded articles.
// Adjacent FUSE reads often need different slices of the same article.
type Provider struct {
	playback    *nntppool.Client
	maintenance *nntppool.Client
	lifetime    context.Context
	stop        context.CancelFunc
	background  sync.WaitGroup

	connections int
	mu          sync.Mutex
	active      map[string]bool
	changed     chan struct{}
	waiting     list.List
	nonPlayback int
	prefetching bool
	warming     context.CancelCauseFunc
	statSweeps  int
	cache       [8]cachedArticle
	next        int
}

type cachedArticle struct {
	id      string
	article Article
}

// NewProvider prepares a TLS-only provider without contacting it.
func NewProvider(ctx context.Context, address, username, password string) (*Provider, error) {
	return NewProviderWithConnections(ctx, address, username, password, DefaultProviderConnections)
}

// NewProviderWithConnections requires 2–8 provider connections. Playback
// has a separate share of the total so maintenance cannot occupy its sockets.
func NewProviderWithConnections(ctx context.Context, address, username, password string, connections int) (*Provider, error) {
	return newProvider(ctx, address, username, password, connections, nil)
}

func newProvider(ctx context.Context, address, username, password string, connections int, roots *x509.CertPool) (*Provider, error) {
	if connections < minProviderConnections || connections > maxProviderConnections {
		return nil, errors.New("NNTP connections must be between 2 and 8")
	}
	host, port, err := net.SplitHostPort(address)
	n, portErr := strconv.ParseUint(port, 10, 16)
	if err != nil || portErr != nil || n == 0 || host == "" || strings.ContainsAny(host, " \t\r\n\x00/@?#") {
		return nil, errors.New("invalid NNTP host or port")
	}
	for _, field := range []string{username, password} {
		if strings.TrimSpace(field) == "" || len(field) > 480 || strings.ContainsAny(field, "\r\n\x00") {
			return nil, errors.New("invalid NNTP credentials")
		}
	}
	lifetime, stop := context.WithCancel(ctx)
	base := nntppool.Provider{
		Name:        "usenet",
		Host:        address,
		Auth:        nntppool.Auth{Username: username, Password: password},
		TLSConfig:   &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12, RootCAs: roots},
		IdleTimeout: time.Minute,
		SkipPing:    true,
	}
	p := &Provider{
		lifetime: lifetime, stop: stop, connections: connections,
		active: make(map[string]bool), changed: make(chan struct{}),
	}
	base.Connections = p.playbackSlots()
	playback, err := nntppool.NewClient(lifetime, []nntppool.Provider{base})
	if err != nil {
		stop()
		return nil, errors.New("creating NNTP playback pool failed")
	}
	base.Connections = p.maintenanceSlots()
	base.StatInflight = statPipelineDepth
	maintenance, err := nntppool.NewClient(lifetime, []nntppool.Provider{base})
	if err != nil {
		stop()
		_ = playback.Close() // The initialization error is the one to report.
		return nil, errors.New("creating NNTP maintenance pool failed")
	}
	p.playback, p.maintenance = playback, maintenance
	return p, nil
}

func (p *Provider) Close() error {
	// Serialize cancellation against starting a new speculative request.
	p.mu.Lock()
	p.stop()
	if p.warming != nil {
		p.warming(context.Canceled)
	}
	p.mu.Unlock()
	p.background.Wait()
	return errors.Join(p.playback.Close(), p.maintenance.Close())
}

func (p *Provider) playbackSlots() int { return (p.connections + 1) / 2 }

func (p *Provider) maintenanceSlots() int { return p.connections / 2 }

// BODY commands interpolate the bare ID inside angle brackets. The RFC 5536
// size limit includes those two brackets.
func validMessageID(id string) bool {
	left, right, ok := strings.Cut(id, "@")
	if !ok || left == "" || right == "" || strings.Contains(right, "@") || len(id) > 248 {
		return false
	}
	for _, r := range id {
		if r < 33 || r > 126 || r == '<' || r == '>' {
			return false
		}
	}
	return true
}

// cached returns the immutable article or a zero value on a miss. Caller holds mu.
func (p *Provider) cached(id string) Article {
	for _, entry := range p.cache {
		if entry.id == id {
			return entry.article
		}
	}
	return Article{}
}

// Prefetch only uses spare capacity. A miss or failed transfer leaves the
// next foreground read free to fetch the article under its own deadline.
func (p *Provider) Prefetch(id string) {
	if !validMessageID(id) || !p.mu.TryLock() {
		return
	}
	defer p.mu.Unlock()
	if p.lifetime.Err() != nil || p.prefetching || p.warming != nil || p.waiting.Len() != 0 ||
		p.nonPlayback >= p.maintenanceSlots() || p.active[id] || p.cached(id).Data != nil {
		return
	}
	p.active[id], p.prefetching = true, true
	p.nonPlayback++
	p.background.Go(func() {
		ctx, cancel := context.WithTimeout(p.lifetime, 3*time.Second)
		defer cancel()
		_, _ = p.request(ctx, id, nntppool.LaneBackground)
	})
}

// Fetch reads an article for admission.
func (p *Provider) Fetch(ctx context.Context, id string) (Article, error) {
	return p.fetch(ctx, id, nntppool.LaneNormal)
}

// FetchPlayback gives a demand read priority at the slot gate and the wire queue.
func (p *Provider) FetchPlayback(ctx context.Context, id string) (Article, error) {
	return p.fetch(ctx, id, nntppool.LanePriority)
}

func (p *Provider) fetch(ctx context.Context, id string, lane nntppool.Lane) (Article, error) {
	if !validMessageID(id) {
		return Article{}, errors.New("invalid NNTP message ID")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	article, err := p.acquire(ctx, id, lane)
	if err != nil || article.Data != nil {
		return article, err
	}
	return p.request(ctx, id, lane)
}

func (p *Provider) request(ctx context.Context, id string, lane nntppool.Lane) (Article, error) {
	defer p.release(id, lane)
	return p.transfer(ctx, id, lane, MaxArticleBytes)
}

// fetchWindow tries the lowest-priority lane without queuing or reserving
// a playback socket. The decoded cap is the expected size of this part.
func (p *Provider) fetchWindow(ctx context.Context, id string, limit int) (Article, bool, error) {
	if !validMessageID(id) || limit <= 0 || limit > MaxArticleBytes {
		return Article{}, false, ErrUnsupported
	}
	if !p.mu.TryLock() {
		return Article{}, false, errWindowBusy
	}
	if ctx.Err() != nil || p.lifetime.Err() != nil {
		p.mu.Unlock()
		return Article{}, false, context.Canceled
	}
	if hit := p.cached(id); hit.Data != nil {
		p.mu.Unlock()
		return hit, false, nil
	}
	if p.prefetching || p.warming != nil || p.statSweeps != 0 || p.waiting.Len() != 0 ||
		p.nonPlayback >= p.maintenanceSlots() || p.active[id] {
		p.mu.Unlock()
		return Article{}, false, errWindowBusy
	}
	deadline, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	ctx, cancel := context.WithCancelCause(deadline)
	p.active[id] = true
	p.nonPlayback++
	p.warming = cancel
	p.background.Add(1)
	p.mu.Unlock()
	defer p.background.Done()
	defer cancel(nil)
	defer func() {
		p.mu.Lock()
		delete(p.active, id)
		p.nonPlayback--
		p.warming = nil
		p.wakeWaiters()
		p.mu.Unlock()
	}()
	if ctx.Err() != nil {
		return Article{}, false, context.Cause(ctx)
	}
	article, err := p.transfer(ctx, id, nntppool.LaneBackground, limit)
	if ctx.Err() != nil {
		err = context.Cause(ctx)
	}
	return article, true, err
}

func (p *Provider) transfer(ctx context.Context, id string, lane nntppool.Lane, limit int) (Article, error) {
	if err := ctx.Err(); err != nil {
		return Article{}, err
	}
	client := p.maintenance
	if lane == nntppool.LanePriority {
		client = p.playback
	}
	var data articleBuffer
	var writer io.Writer = &data
	if limit < MaxArticleBytes {
		writer = limitedArticle{data: &data, limit: limit}
	}
	body, err := client.Fetch(ctx, nntppool.Req{MessageID: id, Writer: writer, Lane: lane})
	if ctx.Err() != nil {
		return Article{}, ctx.Err()
	}
	// Only a definitive miss makes the NZB unusable. Timeouts and
	// unconfirmed misses must not cause a release to be blocklisted.
	if confirmedMissingArticle(err) {
		return Article{}, ErrUnsupported
	}
	if err != nil {
		// A provider error can contain the message ID or the full server reply.
		return Article{}, errors.New("NNTP article fetch failed")
	}
	if body.Encoding != nntppool.EncodingYEnc || !body.CRCValid || len(data) == 0 || len(data) != body.BytesDecoded {
		return Article{}, errors.New("invalid or unverified yEnc article")
	}
	m := body.YEnc
	// nntppool already subtracts one from =ypart begin. A single-part
	// article without =ypart has Part=0 and spans the entire file.
	if m.Part == 0 && m.PartBegin == 0 && m.FileSize == int64(len(data)) {
		m.Part = 1
	}
	if m.Part < 1 || m.Total < 0 || (m.Total != 0 && m.Part > m.Total) ||
		m.PartSize != int64(len(data)) || m.PartBegin < 0 || m.FileSize < m.PartSize ||
		m.PartBegin > m.FileSize-m.PartSize || (m.Part == 1) != (m.PartBegin == 0) {
		return Article{}, errors.New("inconsistent yEnc span")
	}
	article := Article{Data: data, Size: m.FileSize, Begin: m.PartBegin, Part: int(m.Part), Total: int(m.Total)}
	p.mu.Lock()
	p.cache[p.next] = cachedArticle{id, article}
	p.next = (p.next + 1) % len(p.cache)
	p.mu.Unlock()
	return article, nil
}

func confirmedMissingArticle(err error) bool {
	return errors.Is(err, nntppool.ErrArticleNotFound) && !errors.Is(err, nntppool.ErrArticleUnconfirmed)
}

// Stream into a limited writer instead of letting the pool allocate from
// size declarations in an untrusted article.
type articleBuffer []byte

func (b *articleBuffer) Write(data []byte) (int, error) {
	if len(data) > MaxArticleBytes-len(*b) {
		return 0, errors.New("NNTP article exceeds size limit")
	}
	*b = append(*b, data...)
	return len(data), nil
}

type limitedArticle struct {
	data  *articleBuffer
	limit int
}

func (w limitedArticle) Write(data []byte) (int, error) {
	if len(data) > w.limit-len(*w.data) {
		return 0, errors.New("NNTP article exceeds expected size")
	}
	return w.data.Write(data)
}
