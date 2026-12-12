package linear

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Issue relation kind constants used across Linear context, subtree DAGs, and mutations.
const (
	RelationEpic         = "epic"
	RelationParent       = "parent"
	RelationBlockedBy    = "blocked_by"
	RelationBlocks       = "blocks"
	RelationRelated      = "related"
	RelationDuplicates   = "duplicates"
	RelationDuplicatedBy = "duplicated_by"
)

// CreateIssueRelation creates a relation (e.g. RelationBlocks = "blocks" or RelationRelated = "related")
// between two Linear issues. Already-existing duplicate relations are treated idempotently and return nil.
// If the GraphQL endpoint rejects human identifiers (such as "SAC-501") as non-UUIDs, the endpoints are
// resolved via GetIssue and retried automatically.
func (c *Client) CreateIssueRelation(ctx context.Context, issueID, relatedIssueID, relationType string) error {
	issueID = strings.TrimSpace(issueID)
	relatedIssueID = strings.TrimSpace(relatedIssueID)
	if issueID == "" || relatedIssueID == "" {
		return errors.New("linear: issue_id and related_issue_id are required")
	}
	relType := strings.TrimSpace(relationType)
	if relType == "" {
		relType = RelationRelated
	}

	err := c.createIssueRelationDirect(ctx, issueID, relatedIssueID, relType)
	if err == nil || isDuplicateRelationError(err) {
		return nil
	}
	if !isUUIDValidationRelationError(err) || (linearUUIDRe.MatchString(issueID) && linearUUIDRe.MatchString(relatedIssueID)) {
		return err
	}

	resolvedIssueID, resolveErr := c.resolveIssueUUID(ctx, issueID)
	if resolveErr != nil {
		return resolveErr
	}
	resolvedRelatedID, resolveErr := c.resolveIssueUUID(ctx, relatedIssueID)
	if resolveErr != nil {
		return resolveErr
	}
	err = c.createIssueRelationDirect(ctx, resolvedIssueID, resolvedRelatedID, relType)
	if err == nil || isDuplicateRelationError(err) {
		return nil
	}
	return err
}

func (c *Client) createIssueRelationDirect(ctx context.Context, issueID, relatedIssueID, relType string) error {
	const mutation = `mutation CreateIssueRelation($input: IssueRelationCreateInput!) {
		issueRelationCreate(input: $input) {
			success
		}
	}`
	input := map[string]any{
		"issueId":        issueID,
		"relatedIssueId": relatedIssueID,
		"type":           relType,
	}
	var resp struct {
		IssueRelationCreate struct {
			Success bool `json:"success"`
		} `json:"issueRelationCreate"`
	}
	if err := c.doGraphQL(ctx, mutation, map[string]any{"input": input}, &resp); err != nil {
		return err
	}
	if !resp.IssueRelationCreate.Success {
		return fmt.Errorf("linear: issueRelationCreate returned success=false (%s -> %s)", issueID, relatedIssueID)
	}
	return nil
}

func (c *Client) resolveIssueUUID(ctx context.Context, idOrIdentifier string) (string, error) {
	trimmed := strings.TrimSpace(idOrIdentifier)
	if linearUUIDRe.MatchString(trimmed) {
		return trimmed, nil
	}
	iss, err := c.GetIssue(ctx, trimmed)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(iss.ID) == "" {
		return "", fmt.Errorf("linear: issue %q resolved with empty uuid", trimmed)
	}
	return strings.TrimSpace(iss.ID), nil
}

func isDuplicateRelationError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, token := range []string{
		"already exists",
		"duplicate",
		"existing relation",
		"already related",
		"already blocks",
		"already blocked",
		"relation exists",
	} {
		if strings.Contains(msg, token) {
			return true
		}
	}
	return false
}

func isUUIDValidationRelationError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "uuid")
}
