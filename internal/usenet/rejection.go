package usenet

import "errors"

// Reason identifies a rejection using a fixed code independent of release data.
type Reason string

const (
	reasonNZBInvalid         Reason = "nzb_invalid"
	reasonNZBSubject         Reason = "nzb_subject_unsupported"
	reasonNZBNoVideo         Reason = "nzb_no_supported_video"
	reasonNZBPassword        Reason = "nzb_password_layout"
	reasonNZBSegmentGap      Reason = "nzb_segment_gap"
	reasonNZBMixedLayout     Reason = "nzb_mixed_layout"
	reasonNZBArchiveVolumes  Reason = "nzb_archive_volumes"
	reasonBoundaryGeometry   Reason = "boundary_geometry"
	reasonBoundaryVideo      Reason = "boundary_video_signature"
	reasonPlainVideo         Reason = "plaintext_video_unverified"
	reasonArchiveHeader      Reason = "archive_header"
	reasonArchiveMember      Reason = "archive_member"
	reasonArchiveCompression Reason = "archive_compression"
	reasonArchiveSpan        Reason = "archive_span"
	reasonArchiveTail        Reason = "archive_tail"
	reasonArchiveEncryption  Reason = "archive_encryption"
	reasonArchivePassword    Reason = "archive_password_unavailable"
	reasonArchivePasswordBad Reason = "archive_password_unverified"
	reasonArchiveKDF         Reason = "archive_kdf_limit"
	reasonManifestLayout     Reason = "manifest_layout"
	reasonArticleMissing     Reason = "article_missing"
	reasonArticleUnconfirmed Reason = "article_unconfirmed"
	reasonArticleInvalid     Reason = "article_invalid"
)

type rejectionDetail string

const (
	detailSignature        rejectionDetail = "signature"
	detailTruncated        rejectionDetail = "truncated"
	detailChecksum         rejectionDetail = "checksum"
	detailUnsupportedFlags rejectionDetail = "unsupported_flags"
	detailVolumeMismatch   rejectionDetail = "volume_mismatch"
	detailSamplesOnly      rejectionDetail = "samples_only"
	detailSidecarsOnly     rejectionDetail = "sidecars_only"
	detailUnknownSuffix    rejectionDetail = "unknown_suffix"
	detailOpaque           rejectionDetail = "opaque_or_ambiguous"
)

type rejection struct {
	detail rejectionDetail
	reason Reason
	cause  error
}

func (e rejection) Error() string { return e.cause.Error() }
func (e rejection) Unwrap() error { return e.cause }

func reject(reason Reason, cause error) error {
	return rejection{reason: reason, cause: cause}
}

// RejectionReason returns an allowlisted code when that failure was classified.
// Unknown errors have no reason code. Existing errors.Is checks still apply.
func RejectionReason(err error) Reason {
	if rejected, ok := errors.AsType[rejection](err); ok {
		return rejected.reason
	}
	if errors.Is(err, ErrInvalidNZB) {
		return reasonNZBInvalid
	}
	return ""
}

// RejectionDetail returns only a fixed detail belonging to the outer reason.
// Leave inconclusive failures and other reasons unqualified.
func RejectionDetail(err error) string {
	r, ok := errors.AsType[rejection](err)
	if !ok {
		return ""
	}
	switch r.reason {
	case reasonArchiveHeader:
		switch r.detail {
		case detailSignature, detailTruncated, detailChecksum, detailUnsupportedFlags, detailVolumeMismatch:
			return string(r.detail)
		}
	case reasonNZBNoVideo:
		switch r.detail {
		case detailSamplesOnly, detailSidecarsOnly, detailUnknownSuffix, detailOpaque:
			return string(r.detail)
		}
	}
	return ""
}
