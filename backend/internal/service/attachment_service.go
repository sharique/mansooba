package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/sharique/mansooba/internal/domain"
	"github.com/sharique/mansooba/internal/dto"
	"github.com/sharique/mansooba/pkg/logger"
	"go.uber.org/zap"
)

// maxAttachmentsPerIssue is the per-issue attachment cap (FR-011).
const maxAttachmentsPerIssue = 20

// AttachmentStorage is the subset of attachmentstorage.Storage's behavior
// AttachmentService depends on. Defined here (not in the attachmentstorage
// package) so unit tests can stub it — *attachmentstorage.Storage satisfies
// this interface without any changes on its side.
type AttachmentStorage interface {
	// Save writes data under keyPrefix (e.g. "PROJ/PROJ-3" — a project key
	// and issue key) and returns the generated object key.
	Save(ctx context.Context, keyPrefix string, filename string, data []byte, contentType string) (objectKey string, err error)
	PresignGet(ctx context.Context, objectKey, filename string) (string, error)
	Delete(ctx context.Context, objectKey string) error
	DeleteAll(ctx context.Context, objectKeys []string) error
}

// AttachmentService manages file attachments on issues.
type AttachmentService interface {
	Upload(ctx context.Context, issueID, callerID uint, files []dto.AttachmentUploadFile) (*dto.AttachmentUploadResult, error)
	List(ctx context.Context, issueID, callerID uint) ([]*dto.AttachmentResponse, error)
	// GenerateDownloadURL returns a short-lived presigned URL and the
	// attachment's original filename, or an error if the caller isn't a
	// project member. No URL is ever generated for a denied caller
	// (research.md Decision 2).
	GenerateDownloadURL(ctx context.Context, issueID, attachmentID, callerID uint) (url, filename string, err error)
	Delete(ctx context.Context, issueID, attachmentID, callerID uint) error
}

type attachmentService struct {
	attachmentRepo domain.AttachmentRepository
	issueRepo      domain.IssueRepository
	projectRepo    domain.ProjectRepository
	memberRepo     domain.ProjectMemberRepository
	access         Access
	activitySvc    ActivityService
	userRepo       domain.UserRepository
	storage        AttachmentStorage
}

func NewAttachmentService(
	attachmentRepo domain.AttachmentRepository,
	issueRepo domain.IssueRepository,
	projectRepo domain.ProjectRepository,
	memberRepo domain.ProjectMemberRepository,
	activitySvc ActivityService,
	userRepo domain.UserRepository,
	storage AttachmentStorage,
) AttachmentService {
	return &attachmentService{
		attachmentRepo: attachmentRepo,
		issueRepo:      issueRepo,
		projectRepo:    projectRepo,
		memberRepo:     memberRepo,
		access:         NewAccess(projectRepo, memberRepo, userRepo),
		activitySvc:    activitySvc,
		userRepo:       userRepo,
		storage:        storage,
	}
}

// Upload validates the caller's role (member/admin only — viewers are
// rejected, FR-001), then writes each file to storage before creating its
// DB row (research.md Decision 9: S3-write-before-DB-row). A per-file
// storage failure is reported in Rejected, not returned as an error — the
// batch always completes with whatever succeeded (contracts/api-contracts.md).
func (s *attachmentService) Upload(ctx context.Context, issueID, callerID uint, files []dto.AttachmentUploadFile) (*dto.AttachmentUploadResult, error) {
	issue, err := s.issueRepo.FindByID(ctx, issueID)
	if err != nil {
		return nil, err
	}

	if _, err := s.access.RequireProject(ctx, issue.ProjectID, callerID, domain.CapAttachmentWrite); err != nil {
		return nil, err
	}

	count, err := s.attachmentRepo.CountByIssueID(ctx, issueID)
	if err != nil {
		return nil, err
	}
	if count+int64(len(files)) > maxAttachmentsPerIssue {
		return nil, domain.ErrAttachmentCapReached
	}

	project, err := s.projectRepo.FindByID(ctx, issue.ProjectID)
	if err != nil {
		return nil, err
	}
	// e.g. "PROJ/PROJ-3" — objects for an issue live under its project key
	// and issue key, not an opaque numeric ID.
	keyPrefix := project.Key + "/" + issue.Key

	result := &dto.AttachmentUploadResult{
		Uploaded: []dto.AttachmentResponse{},
		Rejected: []dto.AttachmentRejection{},
	}

	for _, f := range files {
		key, err := s.storage.Save(ctx, keyPrefix, f.Filename, f.Data, f.ContentType)
		if err != nil {
			result.Rejected = append(result.Rejected, dto.AttachmentRejection{
				Filename: f.Filename,
				Reason:   s.rejectionReason(issueID, f.Filename, err),
			})
			continue
		}

		a := &domain.Attachment{
			IssueID:     issueID,
			UploaderID:  callerID,
			Filename:    f.Filename,
			ObjectKey:   key,
			ContentType: f.ContentType,
			SizeBytes:   int64(len(f.Data)),
		}
		if err := s.attachmentRepo.Create(ctx, a); err != nil {
			result.Rejected = append(result.Rejected, dto.AttachmentRejection{
				Filename: f.Filename,
				Reason:   "failed to save attachment record",
			})
			continue
		}

		_ = s.activitySvc.Record(ctx, &domain.ActivityEvent{
			IssueID:  issueID,
			ActorID:  callerID,
			Kind:     domain.ActivityAttachmentAdded,
			NewValue: f.Filename,
		})

		result.Uploaded = append(result.Uploaded, s.toResponse(ctx, a))
	}

	return result, nil
}

// List returns an issue's attachments, most-recent-first. Any project
// member — including viewer — may list.
func (s *attachmentService) List(ctx context.Context, issueID, callerID uint) ([]*dto.AttachmentResponse, error) {
	issue, err := s.issueRepo.FindByID(ctx, issueID)
	if err != nil {
		return nil, err
	}
	if _, err := s.access.RequireProject(ctx, issue.ProjectID, callerID, domain.CapProjectView); err != nil {
		return nil, err
	}

	attachments, err := s.attachmentRepo.FindByIssueID(ctx, issueID)
	if err != nil {
		return nil, err
	}

	result := make([]*dto.AttachmentResponse, 0, len(attachments))
	for _, a := range attachments {
		r := s.toResponse(ctx, a)
		result = append(result, &r)
	}
	return result, nil
}

func (s *attachmentService) GenerateDownloadURL(ctx context.Context, issueID, attachmentID, callerID uint) (string, string, error) {
	a, err := s.attachmentRepo.FindByID(ctx, attachmentID)
	if err != nil {
		return "", "", err
	}
	if a.IssueID != issueID {
		return "", "", domain.ErrNotFound
	}

	issue, err := s.issueRepo.FindByID(ctx, issueID)
	if err != nil {
		return "", "", err
	}
	if _, err := s.access.RequireProject(ctx, issue.ProjectID, callerID, domain.CapProjectView); err != nil {
		return "", "", err
	}

	url, err := s.storage.PresignGet(ctx, a.ObjectKey, a.Filename)
	if err != nil {
		return "", "", fmt.Errorf("%w: %v", domain.ErrAttachmentStorageUnavailable, err)
	}
	return url, a.Filename, nil
}

// Delete removes an attachment. Only the original uploader or a project
// admin may delete (FR-006); this mirrors comment_service.go's Delete
// exactly — no independent re-check of the uploader's current role. The S3
// object is removed before the DB row (research.md Decision 9): a failed
// S3 delete leaves the attachment fully intact and retryable.
func (s *attachmentService) Delete(ctx context.Context, issueID, attachmentID, callerID uint) error {
	a, err := s.attachmentRepo.FindByID(ctx, attachmentID)
	if err != nil {
		return err
	}
	if a.IssueID != issueID {
		return domain.ErrNotFound
	}

	issue, err := s.issueRepo.FindByID(ctx, issueID)
	if err != nil {
		return err
	}
	// The uploader may delete their own file while they can still attach files
	// (a viewer cannot); deleting someone else's takes the delete-any capability.
	need := domain.CapAttachmentDeleteAny
	if a.UploaderID == callerID {
		need = domain.CapAttachmentWrite
	}
	if _, err := s.access.RequireProject(ctx, issue.ProjectID, callerID, need); err != nil {
		return err
	}

	if err := s.storage.Delete(ctx, a.ObjectKey); err != nil {
		return fmt.Errorf("%w: %v", domain.ErrAttachmentStorageUnavailable, err)
	}
	if err := s.attachmentRepo.Delete(ctx, attachmentID); err != nil {
		return err
	}

	_ = s.activitySvc.Record(ctx, &domain.ActivityEvent{
		IssueID:  issueID,
		ActorID:  callerID,
		Kind:     domain.ActivityAttachmentRemoved,
		OldValue: a.Filename,
	})

	return nil
}

func (s *attachmentService) toResponse(ctx context.Context, a *domain.Attachment) dto.AttachmentResponse {
	r := dto.AttachmentResponse{
		ID:          a.ID,
		IssueID:     a.IssueID,
		Filename:    a.Filename,
		ContentType: a.ContentType,
		SizeBytes:   a.SizeBytes,
		UploaderID:  a.UploaderID,
		CreatedAt:   a.CreatedAt,
	}
	if u, err := s.userRepo.FindByID(ctx, a.UploaderID); err == nil {
		r.UploaderName = u.Name
	}
	return r
}

// fileFailedReason is what a person is told when storage could not write their
// file, whatever the cause. The cause goes to the server log only: storage
// errors can name the bucket, the endpoint and request ids.
const fileFailedReason = "could not be saved, try again later"

// rejectionReason turns an error from storage.Save into the text shown for a
// rejected file. A file refused because of the file itself (size, type,
// content) keeps its own message, which is safe to show; anything else is
// logged in full and replaced by fileFailedReason.
func (s *attachmentService) rejectionReason(issueID uint, filename string, err error) string {
	if errors.Is(err, domain.ErrAttachmentRejected) {
		return strings.TrimPrefix(err.Error(), domain.ErrAttachmentRejected.Error()+": ")
	}
	logger.Logger.Warn("attachment storage write failed",
		zap.Uint("issueID", issueID), zap.String("filename", filename), zap.Error(err))
	return fileFailedReason
}
