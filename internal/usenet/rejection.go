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

type rejection struct {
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
