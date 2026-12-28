package warmup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/unix"
	"golang.org/x/time/rate"
)

// AuditReport contains only counts, never paths, identities or digests.
// The block counts cover stable, readable media and proof pairs only.
type AuditReport struct {
	Complete     bool  `json:"complete"`
	Canceled     bool  `json:"canceled"`
	Windows      int64 `json:"windows"`
	MissingMedia int64 `json:"missing_media"`
	MissingProof int64 `json:"missing_proof"`
	InvalidProof int64 `json:"invalid_proof"`
	Matched      int64 `json:"matched_blocks"`
	Mismatched   int64 `json:"mismatched_blocks"`
	Unproven     int64 `json:"unproven_blocks"`
	Missing      int64 `json:"missing_blocks"`
	Unsafe       int64 `json:"unsafe"`
	Changed      int64 `json:"changed"`
	Unsupported  int64 `json:"unsupported"`
	Denied       int64 `json:"denied"`
	IOErrors     int64 `json:"io_errors"`
}

// Clean requires positive evidence as well as a completed walk.
func (a AuditReport) Clean() bool {
	return a.Complete && a.Matched > 0 && a.Mismatched == 0 && a.Unproven == 0 && a.Missing == 0 &&
		a.MissingMedia == 0 && a.MissingProof == 0 && a.InvalidProof == 0
}

func (a *AuditReport) issue(err error) {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		a.Canceled = true
	case errors.Is(err, errInvalidChecks):
		a.InvalidProof++
	case errors.Is(err, errAuditChanged):
		a.Changed++
	case errors.Is(err, errAuditUnsafe), errors.Is(err, unix.ELOOP), errors.Is(err, unix.EXDEV), errors.Is(err, unix.ENOTDIR):
		a.Unsafe++
	case errors.Is(err, unix.EACCES), errors.Is(err, unix.EPERM):
		a.Denied++
	case errors.Is(err, errAuditUnsupported), errors.Is(err, unix.ENOSYS), errors.Is(err, unix.EOPNOTSUPP), errors.Is(err, unix.EINVAL):
		a.Unsupported++
	default:
		a.IOErrors++
	}
}

type cacheAudit struct {
	dir          *os.File
	pace         *rate.Limiter
	proof, block []byte
}

// AuditCache reads an offline index without starting a cache or consulting
// config. Pace both metadata and payloads, with at most one block of burst.
func AuditCache(ctx context.Context, path string) (report AuditReport) {
	if ctx.Err() != nil {
		return AuditReport{Canceled: true}
	}
	dir, err := openAuditDirectory(path)
	if err != nil {
		report.issue(err)
		return
	}
	defer func() { _ = dir.Close() }()
	before, err := dir.Stat()
	if err != nil {
		report.issue(err)
		return
	}
	a := cacheAudit{
		dir:   dir,
		pace:  rate.NewLimiter(16<<20, checkBlockSize),
		proof: make([]byte, checksSize(MaxCheckWindowBytes+tailPage-1)),
		block: make([]byte, checkBlockSize),
	}
	for {
		if ctx.Err() != nil {
			report.Canceled = true
			return
		}
		names, err := dir.Readdirnames(64)
		for _, name := range names {
			if a.pace.WaitN(ctx, 4096) != nil {
				report.Canceled = true
				return
			}
			if err := a.entry(ctx, name, &report); err != nil {
				report.issue(err)
				if report.Canceled {
					return
				}
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			report.issue(err)
			return
		}
	}
	if ctx.Err() != nil {
		report.Canceled = true
		return
	}
	if err := auditDirectoryUnchanged(dir, before); err != nil {
		// A moving directory can omit or double-count pairs. Discard its results.
		report = AuditReport{}
		report.issue(err)
		return
	}
	report.Complete = report.Changed+report.Unsafe+report.Unsupported+report.Denied+report.IOErrors == 0
	return
}

func (a *cacheAudit) entry(ctx context.Context, name string, out *AuditReport) error {
	media, proofOnly := strings.CutSuffix(name, checksSuffix)
	stem, tail := strings.CutSuffix(media, tailSuffix)
	if !tail {
		var ok bool
		stem, ok = strings.CutSuffix(media, warmupSuffix)
		if !ok {
			return nil
		}
	}
	// Process pairs at the media entry. Look for an orphan proof without
	// retaining an unbounded set of names or assuming directory order.
	if proofOnly {
		pin, _, err := auditPin(a.dir, media)
		if err == nil {
			_ = pin.Close()
			return nil
		}
		if !errors.Is(err, unix.ENOENT) {
			// A linked or mounted media entry is rejected on its own turn.
			if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.EXDEV) {
				return nil
			}
			return err
		}
	}
	out.Windows++
	key := splitCacheName(stem)
	if key.FileIdx <= 0 || !catchupVictimKey(stem, key) {
		return errAuditUnsafe
	}
	if proofOnly {
		pin, info, err := auditPin(a.dir, name)
		if err != nil {
			return err
		}
		defer func() { _ = pin.Close() }()
		if !singleCheckFile(info) {
			return errAuditUnsafe
		}
		out.MissingMedia++
		return nil
	}
	f, err := openAuditFile(a.dir, media)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	proof, err := openAuditFile(a.dir, media+checksSuffix)
	if errors.Is(err, unix.ENOENT) {
		out.MissingProof++
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = proof.Close() }()
	counts, err := a.check(ctx, key, tail, f, proof)
	if current := f.current(a.dir); current != nil {
		return current
	}
	if current := proof.current(a.dir); current != nil {
		return current
	}
	if err != nil {
		return err
	}
	out.Matched += counts.Matched
	out.Mismatched += counts.Mismatched
	out.Unproven += counts.Unproven
	out.Missing += counts.Missing
	return nil
}

func (a *cacheAudit) check(ctx context.Context, key FileKey, tail bool, f, proof auditFile) (result AuditReport, err error) {
	n := proof.version.Size()
	if n < int64(checkHeaderSize) || n > int64(len(a.proof)) {
		return result, errInvalidChecks
	}
	dense, err := proof.dense(0, n)
	if err != nil {
		return result, err
	}
	if !dense {
		return result, errInvalidChecks
	}
	if a.pace.WaitN(ctx, int(n)) != nil {
		return result, context.Canceled
	}
	raw := a.proof[:n]
	if _, err := proof.ReadAt(raw, 0); err != nil {
		return result, err
	}
	w, err := auditWindow(raw, key, tail)
	if err != nil {
		return result, err
	}
	if f.version.Size() > w.length {
		return result, errInvalidChecks
	}
	for off := int64(0); off < w.length; off += checkBlockSize {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		slot := checkSlot(raw, off)
		if [sha256.Size]byte(slot) == [sha256.Size]byte{} {
			result.Unproven++
			continue
		}
		length := min(int64(checkBlockSize), w.length-off)
		dense, err := f.dense(off, length)
		if err != nil {
			return result, err
		}
		if !dense {
			result.Missing++
			continue
		}
		if a.pace.WaitN(ctx, int(length)) != nil {
			return result, context.Canceled
		}
		data := a.block[:length]
		if err := readStoredCandidateFile(ctx, f.File, off, data); err != nil {
			return result, err
		}
		h := w.digest(off)
		_, _ = h.Write(data)
		if bytes.Equal(h.Sum(nil), slot) {
			result.Matched++
		} else {
			result.Mismatched++
		}
	}
	return result, nil
}

// V1 stores its own geometry. Accept the possible configured MiB windows,
// including the older unaligned tail and the current page-aligned form.
func auditWindow(raw []byte, key FileKey, tail bool) (checkWindow, error) {
	if len(raw) < checkHeaderSize {
		return checkWindow{}, errInvalidChecks
	}
	if !bytes.HasPrefix(raw, []byte(checkMagic)) {
		if bytes.HasPrefix(raw, []byte("FLDCHK")) {
			return checkWindow{}, errAuditUnsupported
		}
		return checkWindow{}, errInvalidChecks
	}
	const fields = len(checkMagic) + 40
	value := func(i int) int64 { return int64(binary.BigEndian.Uint64(raw[fields+8*i:])) }
	size, kind, start, length := value(1), value(2), value(3), value(4)
	if string(raw[len(checkMagic):fields]) != key.Hash || value(0) != int64(key.FileIdx) || size <= 0 ||
		length <= 0 || length > size || checksSize(length) != int64(len(raw)) || value(5) != checkBlockSize {
		return checkWindow{}, errInvalidChecks
	}
	if tail {
		if kind != 1 || start != size-length || start > 0 && length%checkBlockSize != 0 &&
			(length < checkBlockSize || start%tailPage != 0 || length%checkBlockSize >= tailPage) {
			return checkWindow{}, errInvalidChecks
		}
	} else if kind != 0 || start != 0 || length > MaxCheckWindowBytes || length != size && length%checkBlockSize != 0 {
		return checkWindow{}, errInvalidChecks
	}
	return checkWindow{length: length, header: raw[:checkHeaderSize]}, nil
}
