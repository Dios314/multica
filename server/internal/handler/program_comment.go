package handler

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// CommentTriggerProgramResponse mirrors CommentTriggerAgentResponse for
// previewing explicit Program mentions without mutating state.
type CommentTriggerProgramResponse struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Source string `json:"source"`
	Reason string `json:"reason"`
}

func hasProgramMention(mentions []util.Mention) bool {
	for _, mention := range mentions {
		if mention.Type == "program" {
			return true
		}
	}
	return false
}

// activeProgramMentionIDs returns the deduplicated, normalized Program UUIDs
// explicitly mentioned in an active (non-/note) comment body, in source order.
func activeProgramMentionIDs(content string) []string {
	if isNoteComment(content) {
		return nil
	}
	mentions := util.ParseMentions(content)
	out := make([]string, 0)
	seen := make(map[string]struct{})
	for _, mention := range mentions {
		if mention.Type != "program" {
			continue
		}
		if _, dup := seen[mention.ID]; dup {
			continue
		}
		seen[mention.ID] = struct{}{}
		out = append(out, mention.ID)
	}
	return out
}

// newlyActiveProgramMentionIDs returns Program UUIDs active in newContent that
// were NOT active in lockedOldContent. Comparing active sets handles /note
// toggles as well as removal-then-reintroduction.
func newlyActiveProgramMentionIDs(lockedOldContent, newContent string) []string {
	oldActive := make(map[string]struct{})
	for _, id := range activeProgramMentionIDs(lockedOldContent) {
		oldActive[id] = struct{}{}
	}
	next := activeProgramMentionIDs(newContent)
	added := make([]string, 0, len(next))
	for _, id := range next {
		if _, existed := oldActive[id]; existed {
			continue
		}
		added = append(added, id)
	}
	return added
}

// admitProgramMentionsInTx admits one durable Run per distinct newly-active
// Program mention inside the comment's own write transaction. Domain/auth
// denials are recorded as blocked CommentTriggerOutcomes so the comment still
// saves; infrastructure errors are returned so the entire transaction rolls
// back atomically.
func (h *Handler) admitProgramMentionsInTx(
	ctx context.Context,
	qtx *db.Queries,
	r *http.Request,
	issue db.Issue,
	comment db.Comment,
	targetIDs []string,
) ([]CommentTriggerOutcome, error) {
	if len(targetIDs) == 0 {
		return nil, nil
	}
	wsID := uuidToString(issue.WorkspaceID)
	caller, callerErr := h.resolveProgramCallerFromRequest(ctx, qtx, r, wsID)
	if callerErr != nil {
		var pe *programHTTPError
		if !errors.As(callerErr, &pe) {
			return nil, callerErr
		}
		outcomes := make([]CommentTriggerOutcome, 0, len(targetIDs))
		reason := programErrorToDispatchReason(callerErr)
		for _, id := range targetIDs {
			outcomes = append(outcomes, CommentTriggerOutcome{
				TargetType: "program",
				TargetID:   id,
				Status:     DispatchBlocked,
				ReasonCode: reason,
			})
		}
		return outcomes, nil
	}

	pr, prErr := resolveSingleProgramLocalDirResource(ctx, qtx, issue.WorkspaceID, issue.ProjectID)
	if prErr != nil {
		var pe *programHTTPError
		if !errors.As(prErr, &pe) {
			return nil, prErr
		}
		outcomes := make([]CommentTriggerOutcome, 0, len(targetIDs))
		reason := programErrorToDispatchReason(prErr)
		for _, id := range targetIDs {
			outcomes = append(outcomes, CommentTriggerOutcome{
				TargetType: "program",
				TargetID:   id,
				Status:     DispatchBlocked,
				ReasonCode: reason,
			})
		}
		return outcomes, nil
	}

	outcomes := make([]CommentTriggerOutcome, 0, len(targetIDs))
	issueIDStr := uuidToString(issue.ID)
	commentIDStr := uuidToString(comment.ID)
	revStr := strconv.FormatInt(comment.Revision, 10)
	for _, id := range targetIDs {
		programID, err := util.ParseUUID(id)
		if err != nil {
			outcomes = append(outcomes, CommentTriggerOutcome{
				TargetType: "program",
				TargetID:   id,
				Status:     DispatchBlocked,
				ReasonCode: ReasonTargetUnavailable,
			})
			continue
		}
		eventID := "mention/" + commentIDStr + "/" + revStr + "/" + uuidToString(programID)
		run, replayed, runErr := h.AdmitProgramRunWithQueries(ctx, qtx, AdmitProgramRunInput{
			WorkspaceID:       issue.WorkspaceID,
			ProgramID:         programID,
			ProjectID:         issue.ProjectID,
			ProjectResourceID: pr.ID,
			SourceKind:        "issue",
			SourceID:          issueIDStr,
			EventID:           eventID,
			IssueID:           issue.ID,
			ActorType:         caller.actorType,
			ActorID:           caller.actorUUID,
			UserID:            caller.userUUID,
			Principals:        caller.principals,
		})
		if runErr != nil {
			var pe *programHTTPError
			if !errors.As(runErr, &pe) {
				// Infrastructure failure: roll back the enclosing comment write.
				return nil, runErr
			}
			outcomes = append(outcomes, CommentTriggerOutcome{
				TargetType: "program",
				TargetID:   id,
				Status:     DispatchBlocked,
				ReasonCode: programErrorToDispatchReason(runErr),
			})
			continue
		}
		status, reason := DispatchQueued, ReasonQueued
		if replayed {
			status, reason = DispatchCoalesced, ReasonCoalesced
		}
		outcomes = append(outcomes, CommentTriggerOutcome{
			TargetType:   "program",
			TargetID:     id,
			Status:       status,
			ReasonCode:   reason,
			ProgramRunID: uuidToPtr(run.ID),
		})
	}
	return outcomes, nil
}

// previewCommentProgramMentions evaluates active Program mentions for
// PreviewCommentTriggers with zero side effects or durable state writes.
func (h *Handler) previewCommentProgramMentions(
	ctx context.Context,
	r *http.Request,
	issue db.Issue,
	editingComment *db.Comment,
	content string,
) ([]CommentTriggerProgramResponse, []CommentTriggerOutcome) {
	var targetIDs []string
	if editingComment != nil {
		targetIDs = newlyActiveProgramMentionIDs(editingComment.Content, content)
	} else {
		targetIDs = activeProgramMentionIDs(content)
	}
	if len(targetIDs) == 0 {
		return nil, nil
	}
	wsID := uuidToString(issue.WorkspaceID)
	programs := make([]CommentTriggerProgramResponse, 0, len(targetIDs))
	blocked := make([]CommentTriggerOutcome, 0)
	for _, id := range targetIDs {
		progUUID, err := util.ParseUUID(id)
		if err != nil {
			blocked = append(blocked, CommentTriggerOutcome{
				TargetType: "program",
				TargetID:   id,
				Status:     DispatchBlocked,
				ReasonCode: ReasonTargetUnavailable,
			})
			continue
		}
		_, prog, _, err := h.validateProgramExecutionReadiness(ctx, h.Queries, r, wsID, issue.ProjectID, progUUID)
		if err != nil {
			blocked = append(blocked, CommentTriggerOutcome{
				TargetType: "program",
				TargetID:   id,
				Status:     DispatchBlocked,
				ReasonCode: programErrorToDispatchReason(err),
			})
			continue
		}
		programs = append(programs, CommentTriggerProgramResponse{
			ID:     uuidToString(prog.ID),
			Name:   prog.Name,
			Source: "mention_program",
			Reason: "This program was mentioned in the comment.",
		})
	}
	return programs, blocked
}

// replayProgramCommentOutcomes returns the authorized original Program mention
// outcomes from revision 1 of a comment without re-parsing any later edits.
func (h *Handler) replayProgramCommentOutcomes(ctx context.Context, r *http.Request, comment db.Comment) []CommentTriggerOutcome {
	wsID := uuidToString(comment.WorkspaceID)
	caller, err := h.resolveProgramCallerFromRequest(ctx, h.Queries, r, wsID)
	if err != nil {
		return nil
	}
	hidden, err := h.hiddenProjects(r, wsID)
	if err != nil {
		return nil
	}
	prefix := "mention/" + uuidToString(comment.ID) + "/1/"
	runs, err := h.Queries.ListProgramRunsByOriginPrefix(ctx, db.ListProgramRunsByOriginPrefixParams{
		WorkspaceID: caller.wsUUID,
		SourceKind:  "issue",
		SourceID:    uuidToString(comment.IssueID),
		Column4:     pgtype.Text{String: prefix, Valid: true},
	})
	if err != nil || len(runs) == 0 {
		return nil
	}
	outcomes := make([]CommentTriggerOutcome, 0, len(runs))
	for _, run := range runs {
		if !h.canReadProgramRun(ctx, h.Queries, hidden, run) {
			continue
		}
		outcomes = append(outcomes, CommentTriggerOutcome{
			TargetType:   "program",
			TargetID:     uuidToString(run.ProgramID),
			Status:       DispatchCoalesced,
			ReasonCode:   ReasonCoalesced,
			ProgramRunID: uuidToPtr(run.ID),
		})
	}
	return outcomes
}
