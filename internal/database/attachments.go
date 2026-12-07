package database

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"gogs.io/gogs/internal/api/v1types"
	"gogs.io/gogs/internal/conf"
	"gogs.io/gogs/internal/errx"
)

// Attachment represents an attachment of issue/comment/release.
type Attachment struct {
	ID        int64
	UUID      string `gorm:"size:40;uniqueIndex:UQE_attachment_uuid"`
	IssueID   int64  `gorm:"index:IDX_attachment_issue_id"`
	CommentID int64
	ReleaseID int64 `gorm:"index:IDX_attachment_release_id"`
	// UploaderID is the user who uploaded the file, the only one who can
	// download it before it is attached to an issue, a comment or a release.
	UploaderID int64
	Name       string
	// Sha256 is the hexadecimal SHA-256 digest of the file content, computed
	// when the file is received.
	Sha256 string `gorm:"size:64"`
	// ReplacedByID is the ID of the attachment that supersedes this one on a
	// published release, or 0 when this attachment is the current version. A
	// superseded attachment keeps its file and its link to the release, so the
	// version the release once offered stays traceable.
	ReplacedByID int64

	Created     time.Time `json:"-" gorm:"-"`
	CreatedUnix int64
}

// BeforeCreate implements the GORM create hook.
func (a *Attachment) BeforeCreate(tx *gorm.DB) error {
	if a.CreatedUnix == 0 {
		a.CreatedUnix = tx.NowFunc().Unix()
	}
	return nil
}

// AfterFind implements the GORM query hook.
func (a *Attachment) AfterFind(_ *gorm.DB) error {
	a.Created = time.Unix(a.CreatedUnix, 0).Local()
	return nil
}

// AttachmentLocalPath returns where attachment is stored in local file system based on given UUID.
func AttachmentLocalPath(uuid string) string {
	return path.Join(conf.Attachment.Path, uuid[0:1], uuid[1:2], uuid)
}

// LocalPath returns where attachment is stored in local file system.
func (a *Attachment) LocalPath() string {
	return AttachmentLocalPath(a.UUID)
}

// APIFormat returns the API format of the attachment.
func (a *Attachment) APIFormat() *v1types.RepositoryAttachment {
	return &v1types.RepositoryAttachment{
		ID:          a.ID,
		UUID:        a.UUID,
		Name:        a.Name,
		SHA256:      a.Sha256,
		DownloadURL: conf.Server.ExternalURL + "attachments/" + a.UUID,
	}
}

var _ errx.NotFound = (*ErrAttachmentNotExist)(nil)

type ErrAttachmentNotExist struct {
	args map[string]any
}

func IsErrAttachmentNotExist(err error) bool {
	_, ok := err.(ErrAttachmentNotExist)
	return ok
}

func (err ErrAttachmentNotExist) Error() string {
	return fmt.Sprintf("attachment does not exist: %v", err.args)
}

func (ErrAttachmentNotExist) NotFound() bool {
	return true
}

// AttachmentsStore is the storage layer for files attached to issues, comments
// and releases.
type AttachmentsStore struct {
	db *gorm.DB
}

func newAttachmentsStore(db *gorm.DB) *AttachmentsStore {
	return &AttachmentsStore{db: db}
}

// Create stores the content of r as a new attachment uploaded by the user with
// given ID, which is not attached to anything yet.
func (s *AttachmentsStore) Create(ctx context.Context, uploaderID int64, name string, r io.Reader) (*Attachment, error) {
	attach := &Attachment{
		UUID:       uuid.New().String(),
		UploaderID: uploaderID,
		Name:       name,
	}

	localPath := attach.LocalPath()
	err := os.MkdirAll(path.Dir(localPath), os.ModePerm)
	if err != nil {
		return nil, errors.Wrap(err, "create directory")
	}

	fw, err := os.Create(localPath)
	if err != nil {
		return nil, errors.Wrap(err, "create file")
	}
	digest := sha256.New()
	_, err = io.Copy(fw, io.TeeReader(r, digest))
	if closeErr := fw.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(localPath)
		return nil, errors.Wrap(err, "write file")
	}
	attach.Sha256 = hex.EncodeToString(digest.Sum(nil))

	if err = s.db.WithContext(ctx).Create(attach).Error; err != nil {
		// Nothing refers to the file without the row.
		_ = os.Remove(localPath)
		return nil, err
	}
	return attach, nil
}

// GetByUUID returns the attachment with given UUID. It returns
// ErrAttachmentNotExist when not found.
func (s *AttachmentsStore) GetByUUID(ctx context.Context, uuid string) (*Attachment, error) {
	if !isValidUUID(uuid) {
		return nil, ErrAttachmentNotExist{args: map[string]any{"uuid": uuid}}
	}

	attach := new(Attachment)
	err := s.db.WithContext(ctx).Where("uuid = ?", uuid).First(attach).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrAttachmentNotExist{args: map[string]any{"uuid": uuid}}
		}
		return nil, err
	}
	return attach, nil
}

// unboundAttachmentCond matches attachments that are not yet linked to any
// issue, comment, or release. Attachments do not record their repository, so
// only unbound ones may be linked to prevent claiming attachments of other
// repositories by UUID.
const unboundAttachmentCond = "issue_id = 0 AND comment_id = 0 AND release_id = 0"

// bindToRelease attaches the unattached attachments with given UUIDs to the
// release with given ID.
func (s *AttachmentsStore) bindToRelease(ctx context.Context, releaseID int64, uuids []string) error {
	uuids = slices.DeleteFunc(slices.Clone(uuids), func(s string) bool { return !isValidUUID(s) })
	if len(uuids) == 0 {
		return nil
	}
	return s.db.WithContext(ctx).Model(new(Attachment)).Where(unboundAttachmentCond).Where("uuid IN ?", uuids).Update("release_id", releaseID).Error
}

// Bind attaches the unattached attachments with given UUIDs to the issue, and
// to the comment when commentID is not 0, e.g., files added while editing
// them. UUIDs of attachments that are already attached are skipped.
func (s *AttachmentsStore) Bind(ctx context.Context, issueID, commentID int64, uuids []string) error {
	uuids = slices.DeleteFunc(slices.Clone(uuids), func(s string) bool { return !isValidUUID(s) })
	if len(uuids) == 0 {
		return nil
	}
	return s.db.WithContext(ctx).Model(new(Attachment)).Where(unboundAttachmentCond).Where("uuid IN ?", uuids).
		Updates(map[string]any{"issue_id": issueID, "comment_id": commentID}).Error
}

// ListByIssueID returns the attachments of the issue with given ID, excluding
// those of its comments.
func (s *AttachmentsStore) ListByIssueID(ctx context.Context, issueID int64) ([]*Attachment, error) {
	return s.listBy(ctx, "issue_id = ? AND comment_id = 0", issueID)
}

// ListByCommentID returns the attachments of the comment with given ID.
func (s *AttachmentsStore) ListByCommentID(ctx context.Context, commentID int64) ([]*Attachment, error) {
	return s.listBy(ctx, "comment_id = ?", commentID)
}

// ListByReleaseID returns the current attachments of the release with given
// ID, without the ones a newer version replaced.
func (s *AttachmentsStore) ListByReleaseID(ctx context.Context, releaseID int64) ([]*Attachment, error) {
	return s.listBy(ctx, "release_id = ? AND replaced_by_id = 0", releaseID)
}

// Supersede marks each attachment with an ID in replacedBy as replaced by the
// attachment with the ID it maps to, and links it back to the release with
// given ID, which an update of the release detached it from. The superseded
// attachment keeps its file, so the version a published release once offered
// stays traceable and downloadable.
func (s *AttachmentsStore) Supersede(ctx context.Context, releaseID int64, replacedBy map[int64]int64) error {
	for oldID, newID := range replacedBy {
		err := s.db.WithContext(ctx).Model(new(Attachment)).Where("id = ?", oldID).
			Updates(map[string]any{"release_id": releaseID, "replaced_by_id": newID}).Error
		if err != nil {
			return errors.Wrapf(err, "supersede attachment %d", oldID)
		}
	}
	return nil
}

// listBy returns the attachments that match the condition on given ID. An ID
// that is not positive matches none, because 0 means "not attached to one".
func (s *AttachmentsStore) listBy(ctx context.Context, cond string, id int64) ([]*Attachment, error) {
	attachments := make([]*Attachment, 0, 5)
	if id <= 0 {
		return attachments, nil
	}
	return attachments, s.db.WithContext(ctx).Where(cond, id).Order("id").Find(&attachments).Error
}

// Delete deletes given attachments, and their files when remove is true.
func (s *AttachmentsStore) Delete(ctx context.Context, remove bool, attachments ...*Attachment) error {
	for _, a := range attachments {
		if remove {
			err := os.Remove(a.LocalPath())
			if err != nil && !os.IsNotExist(err) {
				return errors.Wrapf(err, "remove file of attachment %d", a.ID)
			}
		}

		// Delete by ID alone, because the other fields may be stale, e.g., a release
		// detaches its files before deleting those that were left out.
		err := s.db.WithContext(ctx).Delete(new(Attachment), a.ID).Error
		if err != nil {
			return errors.Wrapf(err, "delete attachment %d", a.ID)
		}
	}
	return nil
}

// DeleteByCommentID deletes the attachments of the comment with given ID, and
// their files when remove is true.
func (s *AttachmentsStore) DeleteByCommentID(ctx context.Context, commentID int64, remove bool) error {
	attachments, err := s.ListByCommentID(ctx, commentID)
	if err != nil {
		return errors.Wrap(err, "list attachments")
	}
	return s.Delete(ctx, remove, attachments...)
}
