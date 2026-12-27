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
	maxStandardConnections     = 8
	tenViewerConnections       = 12
	statPipelineDepth          = 16
	tenViewerCacheBytes        = 96 << 20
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
	bodies      bodyHistory

	connections int
	mu          sync.Mutex
	active      map[string]bool
	changed     chan struct{}
	waiting     list.List
	nonPlayback int
	hint        *prefetchFlight
	warming     context.CancelCauseFunc
	statSweeps  int
	cache       [48]cachedArticle
	next        int
	cacheCount  int
	cacheBytes  int
}

type cachedArticle struct {
	id      string
	article Article
}

// NewProvider prepares a TLS-only provider without contacting it.
func NewProvider(ctx context.Context, address, username, password string) (*Provider, error) {
	return NewProviderWithConnections(ctx, address, username, password, DefaultProviderConnections)
}

// ValidateProviderConnections checks the configured NNTP connection total.
func ValidateProviderConnections(connections int) error {
	if (connections >= minProviderConnections && connections <= maxStandardConnections) ||
		connections == tenViewerConnections {
		return nil
	}
	return errors.New("NNTP connections must be between 2 and 8, or exactly 12")
}

// NewProviderWithConnections accepts 2–8 or 12 provider connections. Playback
// has a separate share of the total so maintenance cannot occupy its sockets.
func NewProviderWithConnections(ctx context.Context, address, username, password string, connections int) (*Provider, error) {
	return newProvider(ctx, address, username, password, connections, nil)
}

func newProvider(ctx context.Context, address, username, password string, connections int, roots *x509.CertPool) (*Provider, error) {
	if err := ValidateProviderConnections(connections); err != nil {
		return nil, err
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
	traffic.Lock()
	traffic.pools[playback] = struct{}{}
	traffic.pools[maintenance] = struct{}{}
	traffic.Unlock()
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
	err := errors.Join(p.playback.Close(), p.maintenance.Close())
	traffic.Lock()
	delete(traffic.pools, p.playback)
	delete(traffic.pools, p.maintenance)
	traffic.Unlock()
	return err
}

func (p *Provider) playbackSlots() int { return p.connections - p.maintenanceSlots() }

func (p *Provider) maintenanceSlots() int {
	if p.connections == tenViewerConnections {
		return 2
	}
	return p.connections / 2
}

func (p *Provider) cacheEntries() int {
	if p.connections == tenViewerConnections {
		return len(p.cache)
	}
	return 8
}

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
	count := p.cacheEntries()
	if p.connections == tenViewerConnections {
		count = p.cacheCount
	}
	for _, entry := range p.cache[:count] {
		if entry.id == id {
			return entry.article
		}
	}
	return Article{}
}

// remember stores a verified article. Caller holds mu.
func (p *Provider) remember(id string, article Article, byteLimit int) {
	if p.connections != tenViewerConnections {
		p.cache[p.next] = cachedArticle{id, article}
		p.next = (p.next + 1) % p.cacheEntries()
		return
	}
	size := cap(article.Data)
	if size > byteLimit || p.cached(id).Data != nil {
		return
	}

	// Entries are ordered oldest first. Compact once after all evictions.
	evicted := 0
	for p.cacheCount-evicted >= len(p.cache) || p.cacheBytes > byteLimit-size {
		p.cacheBytes -= cap(p.cache[evicted].article.Data)
		evicted++
	}
	if evicted > 0 {
		remaining := copy(p.cache[:], p.cache[evicted:p.cacheCount])
		clear(p.cache[remaining:p.cacheCount])
		p.cacheCount = remaining
	}
	p.cache[p.cacheCount] = cachedArticle{id, article}
	p.cacheCount++
	p.cacheBytes += size
}

// Fetch reads an article for admission.
func (p *Provider) Fetch(ctx context.Context, id string) (Article, error) {
	article, _, err := p.fetch(ctx, id, nntppool.LaneNormal)
	return article, err
}

// FetchPlayback gives a demand read priority at the slot gate and the wire queue.
func (p *Provider) FetchPlayback(ctx context.Context, id string) (Article, error) {
	article, _, err := p.fetch(ctx, id, nntppool.LanePriority)
	return article, err
}

func (p *Provider) fetch(ctx context.Context, id string, lane nntppool.Lane) (Article, payloadSource, error) {
	if !validMessageID(id) {
		return Article{}, sourceUnknown, errors.New("invalid NNTP message ID")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	article, source, err := p.acquire(ctx, id, lane)
	if source == sourceRAM {
		noteArticleHit()
	}
	if err != nil || article.Data != nil {
		return article, source, err
	}
	article, err = p.request(ctx, id, lane)
	return article, source, err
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
		noteArticleHit()
		return hit, false, nil
	}
	if p.hint != nil || p.warming != nil || p.statSweeps != 0 || p.waiting.Len() != 0 ||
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
	traffic.Lock()
	traffic.stats.RAMMisses++
	traffic.stats.ActiveTransfers++
	traffic.Unlock()
	body, err := client.Fetch(ctx, nntppool.Req{MessageID: id, Writer: writer, Lane: lane})
	traffic.Lock()
	traffic.stats.ActiveTransfers--
	traffic.Unlock()
	if cause := ctx.Err(); cause != nil {
		p.bodies.note(bodyFailure(cause))
		if lane == nntppool.LanePriority && errors.Is(cause, context.DeadlineExceeded) {
			return Article{}, providerFailure{cause, ErrProviderTimeout}
		}
		return Article{}, cause
	}
	// Only a definitive miss makes the NZB unusable. Timeouts and
	// unconfirmed misses must not cause a release to be blocklisted.
	if confirmedMissingArticle(err) {
		p.bodies.note(bodyMissing)
		return Article{}, reject(reasonArticleMissing, ErrUnsupported)
	}
	if err != nil {
		p.bodies.note(bodyFailure(err))
		// A provider error can contain the message ID or the full server reply.
		safe := reject(reasonArticleUnconfirmed, errors.New("NNTP article fetch failed"))
		if lane == nntppool.LaneNormal {
			return Article{}, probeError(err, safe)
		}
		if cause, ok := errors.AsType[net.Error](err); lane == nntppool.LanePriority && ok && cause.Timeout() {
			return Article{}, providerFailure{safe, ErrProviderTimeout}
		}
		return Article{}, safe
	}
	if body.Encoding != nntppool.EncodingYEnc || !body.CRCValid || len(data) == 0 || len(data) != body.BytesDecoded {
		p.bodies.note(bodyInvalid)
		return Article{}, invalidArticle(lane, "invalid or unverified yEnc article")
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
		p.bodies.note(bodyInvalid)
		return Article{}, invalidArticle(lane, "inconsistent yEnc span")
	}
	traffic.Lock()
	traffic.stats.DownloadedBytes += uint64(len(data))
	traffic.stats.DownloadedArticles++
	traffic.Unlock()
	article := Article{Data: data, Size: m.FileSize, Begin: m.PartBegin, Part: int(m.Part), Total: int(m.Total)}
	p.mu.Lock()
	p.remember(id, article, tenViewerCacheBytes)
	p.mu.Unlock()
	p.bodies.note(bodyVerified)
	return article, nil
}

// These markers classify evidence without changing the existing safe error,
// its rejection reason or its status. Never retain the raw NNTP reply.
var (
	ErrProviderTimeout = errors.New("NNTP provider timeout")
	ErrProviderOther   = errors.New("NNTP provider error")
)

type providerFailure struct {
	error
	kind error
}

func (e providerFailure) Unwrap() error        { return e.error }
func (e providerFailure) Is(target error) bool { return target == e.kind }

func invalidArticle(lane nntppool.Lane, message string) error {
	safe := reject(reasonArticleInvalid, errors.New(message))
	if lane == nntppool.LaneNormal {
		return providerFailure{safe, ErrProviderOther}
	}
	return safe
}

// probeError is shared by admission BODY and STAT. An expired context also
// implements net.Error, and a pool attempt may expire before dispatch.
func probeError(raw, safe error) error {
	if attempt, ok := errors.AsType[*nntppool.AttemptTimeoutError](raw); ok {
		if attempt.Phase == nntppool.PhaseResponse {
			return providerFailure{safe, ErrProviderTimeout}
		}
		return safe
	}
	if errors.Is(raw, context.DeadlineExceeded) || errors.Is(raw, context.Canceled) {
		return safe
	}
	if cause, ok := errors.AsType[net.Error](raw); ok && cause.Timeout() {
		return providerFailure{safe, ErrProviderTimeout}
	}
	if reply, ok := errors.AsType[*nntppool.Error](raw); ok {
		return probeStatus(reply.Code, safe)
	}
	if errors.Is(raw, nntppool.ErrCRCMismatch) || errors.Is(raw, nntppool.ErrProtocolDesync) {
		return providerFailure{safe, ErrProviderOther}
	}
	return safe
}

// STAT can return a status without an error. Accept invalid successful
// replies and explicit service faults, leaving auth and access denials out.
func probeStatus(code int, safe error) error {
	if (code >= 200 && code < 300) || code == 400 || code == 403 || code == 503 {
		return providerFailure{safe, ErrProviderOther}
	}
	return safe
}

// PlaybackFailure classifies a failed demand read for aggregate telemetry.
// Only a definitive provider miss counts as a missing article.
func PlaybackFailure(err error) string {
	if errors.Is(err, ErrProviderTimeout) {
		return "provider_timeout"
	}
	switch RejectionReason(err) {
	case reasonArticleMissing:
		return "article_missing"
	case reasonArticleUnconfirmed, reasonArticleInvalid:
		return "provider_other"
	default:
		return "local"
	}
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
