package linear

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// IssueAttachment captures an external or uploaded attachment linked on a Linear issue.
type IssueAttachment struct {
	ID       string `json:"id"`
	Title    string `json:"title,omitempty"`
	Subtitle string `json:"subtitle,omitempty"`
	URL      string `json:"url"`
}

// LinearDocument captures a native Linear Document attached to an issue or ancestor.
type LinearDocument struct {
	ID        string `json:"id"`
	Title     string `json:"title,omitempty"`
	Content   string `json:"content,omitempty"`
	URL       string `json:"url,omitempty"`
	UpdatedAt string `json:"updatedAt,omitempty"`
}

// RelatedIssue captures a linked Linear issue (parent/epic, blocking, blocked-by, or related).
type RelatedIssue struct {
	ID                   string            `json:"id"`
	Identifier           string            `json:"identifier"`
	Title                string            `json:"title"`
	Description          string            `json:"description,omitempty"`
	URL                  string            `json:"url,omitempty"`
	State                WorkflowState     `json:"state"`
	Labels               []IssueLabel      `json:"labels,omitempty"`
	Comments             []Comment         `json:"comments,omitempty"`
	Attachments          []IssueAttachment `json:"attachments,omitempty"`
	AttachmentsTruncated bool              `json:"attachments_truncated,omitempty"`
	Documents            []LinearDocument  `json:"documents,omitempty"`
	DocumentsTruncated   bool              `json:"documents_truncated,omitempty"`
	RelationKind         string            `json:"relation_kind"`
}

// IssueContext holds an issue together with its chronological comments, attachments, documents,
// parent/epic ancestry, and linked issue relations (blocking, blocked-by, related, duplicate).
type IssueContext struct {
	Issue                Issue             `json:"issue"`
	Comments             []Comment         `json:"comments,omitempty"`
	Attachments          []IssueAttachment `json:"attachments,omitempty"`
	AttachmentsTruncated bool              `json:"attachments_truncated,omitempty"`
	Documents            []LinearDocument  `json:"documents,omitempty"`
	DocumentsTruncated   bool              `json:"documents_truncated,omitempty"`
	DocumentWarnings     []string          `json:"document_warnings,omitempty"`
	Parent               *RelatedIssue     `json:"parent,omitempty"`
	Epic                 *RelatedIssue     `json:"epic,omitempty"`
	Related              []RelatedIssue    `json:"related,omitempty"`
}

type gqlCommentConnection struct {
	Nodes []Comment `json:"nodes"`
}

type gqlLabelConnection struct {
	Nodes []IssueLabel `json:"nodes"`
}

type gqlAttachmentConnection struct {
	Nodes    []IssueAttachment `json:"nodes"`
	PageInfo *gqlPageInfo      `json:"pageInfo,omitempty"`
}

type gqlDocumentConnection struct {
	Nodes    []LinearDocument `json:"nodes"`
	PageInfo *gqlPageInfo     `json:"pageInfo,omitempty"`
}

type gqlParentIssue struct {
	ID          string                   `json:"id"`
	Identifier  string                   `json:"identifier"`
	Title       string                   `json:"title"`
	Description string                   `json:"description"`
	URL         string                   `json:"url"`
	State       WorkflowState            `json:"state"`
	Labels      *gqlLabelConnection      `json:"labels"`
	Attachments *gqlAttachmentConnection `json:"attachments"`
	Documents   *gqlDocumentConnection   `json:"documents"`
	Comments    *gqlCommentConnection    `json:"comments"`
	Parent      *gqlParentIssue          `json:"parent"`
}

type gqlLinkedIssue struct {
	ID          string                `json:"id"`
	Identifier  string                `json:"identifier"`
	Title       string                `json:"title"`
	Description string                `json:"description"`
	URL         string                `json:"url"`
	State       WorkflowState         `json:"state"`
	Comments    *gqlCommentConnection `json:"comments"`
}

type gqlIssueRelation struct {
	Type         string          `json:"type"`
	RelatedIssue *gqlLinkedIssue `json:"relatedIssue"`
	Issue        *gqlLinkedIssue `json:"issue"`
}

type gqlRelationConnection struct {
	Nodes []gqlIssueRelation `json:"nodes"`
}

type gqlPageInfo struct {
	HasNextPage bool   `json:"hasNextPage"`
	EndCursor   string `json:"endCursor"`
}

type gqlChildStub struct {
	ID         string `json:"id"`
	Identifier string `json:"identifier"`
}

type gqlChildConnection struct {
	Nodes    []gqlChildStub `json:"nodes"`
	PageInfo *gqlPageInfo   `json:"pageInfo,omitempty"`
}

type gqlIssueContext struct {
	gqlIssue
	Attachments      *gqlAttachmentConnection `json:"attachments"`
	Documents        *gqlDocumentConnection   `json:"documents"`
	Comments         *gqlCommentConnection    `json:"comments"`
	Parent           *gqlParentIssue          `json:"parent"`
	Children         *gqlChildConnection      `json:"children"`
	Relations        *gqlRelationConnection   `json:"relations"`
	InverseRelations *gqlRelationConnection   `json:"inverseRelations"`
}

const (
	maxHydratedLinearDocuments = 20

	getDocumentContentQuery = `query GetDocumentContent($id: String!) {
	document(id: $id) {
		id
		title
		content
		url
		updatedAt
	}
}`

	getIssueContextQuery = `query GetIssueContext($id: String!) {
	issue(id: $id) {
		id
		identifier
		title
		description
		url
		updatedAt
		state { id name type }
		team { id key name }
		project { id name }
		labels(first: 25) { nodes { id name } }
		children(first: 250) { nodes { id identifier } }
		attachments(first: 25) {
			nodes {
				id
				title
				subtitle
				url
			}
			pageInfo { hasNextPage }
		}
		documents(first: 20) {
			nodes {
				id
				title
				url
				updatedAt
			}
			pageInfo { hasNextPage }
		}
		comments(first: 100) {
			nodes {
				id
				body
				url
				createdAt
				user { id name }
				botActor { id name }
			}
		}
		parent {
			id
			identifier
			title
			description
			url
			state { id name type }
			labels(first: 20) { nodes { id name } }
			attachments(first: 15) {
				nodes {
					id
					title
					subtitle
					url
				}
				pageInfo { hasNextPage }
			}
			documents(first: 10) {
				nodes {
					id
					title
					url
					updatedAt
				}
				pageInfo { hasNextPage }
			}
			comments(first: 30) {
				nodes {
					id
					body
					url
					createdAt
					user { id name }
					botActor { id name }
				}
			}
			parent {
				id
				identifier
				title
				description
				url
				state { id name type }
				labels(first: 20) { nodes { id name } }
				attachments(first: 15) {
					nodes {
						id
						title
						subtitle
						url
					}
					pageInfo { hasNextPage }
				}
				documents(first: 10) {
					nodes {
						id
						title
						url
						updatedAt
					}
					pageInfo { hasNextPage }
				}
				comments(first: 30) {
					nodes {
						id
						body
						url
						createdAt
						user { id name }
						botActor { id name }
					}
				}
			}
		}
		relations(first: 25) {
			nodes {
				type
				relatedIssue {
					id
					identifier
					title
					description
					url
					state { id name type }
					comments(first: 10) {
						nodes {
							id
							body
							url
							createdAt
							user { id name }
							botActor { id name }
						}
					}
				}
			}
		}
		inverseRelations(first: 25) {
			nodes {
				type
				issue {
					id
					identifier
					title
					description
					url
					state { id name type }
					comments(first: 10) {
						nodes {
							id
							body
							url
							createdAt
							user { id name }
							botActor { id name }
						}
					}
				}
			}
		}
	}
}`
)

// GetDocumentContent fetches a single native Linear Document including its full Markdown content.
func (c *Client) GetDocumentContent(ctx context.Context, documentID string) (LinearDocument, error) {
	documentID = strings.TrimSpace(documentID)
	if documentID == "" {
		return LinearDocument{}, errors.New("linear: document id is required")
	}
	var resp struct {
		Document *LinearDocument `json:"document"`
	}
	if err := c.doGraphQL(ctx, getDocumentContentQuery, map[string]any{"id": documentID}, &resp); err != nil {
		return LinearDocument{}, err
	}
	if resp.Document == nil || strings.TrimSpace(resp.Document.ID) == "" {
		return LinearDocument{}, fmt.Errorf("linear: document %q not found", documentID)
	}
	return *resp.Document, nil
}

// GetIssueContext fetches an issue by UUID or identifier together with its chronological comments,
// attachments, native Linear Documents (whose full Markdown bodies are hydrated via bounded
// secondary queries so oversized documents degrade gracefully instead of aborting intake),
// parent/epic ancestry (up to two levels), and outbound/inbound issue relations.
func (c *Client) GetIssueContext(ctx context.Context, idOrIdentifier string) (IssueContext, error) {
	idOrIdentifier = strings.TrimSpace(idOrIdentifier)
	if idOrIdentifier == "" {
		return IssueContext{}, errors.New("linear: issue id is required")
	}

	var resp struct {
		Issue *gqlIssueContext `json:"issue"`
	}
	if err := c.doGraphQL(ctx, getIssueContextQuery, map[string]any{"id": idOrIdentifier}, &resp); err != nil {
		return IssueContext{}, err
	}
	if resp.Issue == nil || resp.Issue.ID == "" {
		return IssueContext{}, fmt.Errorf("linear: issue %q not found", idOrIdentifier)
	}
	out := resp.Issue.toIssueContext()
	c.hydrateIssueContextDocuments(ctx, &out)
	return out, nil
}

func (c *Client) hydrateIssueContextDocuments(ctx context.Context, ic *IssueContext) {
	if ic == nil {
		return
	}
	docSlices := []*[]LinearDocument{&ic.Documents}
	if ic.Epic != nil {
		docSlices = append(docSlices, &ic.Epic.Documents)
	}
	if ic.Parent != nil {
		docSlices = append(docSlices, &ic.Parent.Documents)
	}

	fetched := make(map[string]LinearDocument)
	failed := make(map[string]bool)
	fetchCount := 0
	for _, slicePtr := range docSlices {
		docs := *slicePtr
		for i := range docs {
			id := strings.TrimSpace(docs[i].ID)
			if id == "" || strings.TrimSpace(docs[i].Content) != "" || failed[id] {
				continue
			}
			if cached, ok := fetched[id]; ok {
				mergeHydratedDocument(&docs[i], cached)
				continue
			}
			if fetchCount >= maxHydratedLinearDocuments {
				ic.DocumentsTruncated = true
				continue
			}
			fetchCount++
			full, err := c.GetDocumentContent(ctx, id)
			if err != nil {
				failed[id] = true
				label := cmp.Or(strings.TrimSpace(docs[i].Title), id)
				ic.DocumentWarnings = append(ic.DocumentWarnings, fmt.Sprintf("%s: %v", label, err))
				continue
			}
			fetched[id] = full
			mergeHydratedDocument(&docs[i], full)
		}
	}
}

func mergeHydratedDocument(dst *LinearDocument, src LinearDocument) {
	if strings.TrimSpace(dst.Title) == "" {
		dst.Title = src.Title
	}
	if strings.TrimSpace(dst.URL) == "" {
		dst.URL = src.URL
	}
	if strings.TrimSpace(dst.UpdatedAt) == "" {
		dst.UpdatedAt = src.UpdatedAt
	}
	dst.Content = src.Content
}

func (g gqlIssueContext) toIssueContext() IssueContext {
	out := IssueContext{
		Issue: g.toIssue(),
	}
	if g.Comments != nil && len(g.Comments.Nodes) > 0 {
		out.Comments = sortCommentsChronologically(g.Comments.Nodes)
	}
	out.Attachments, out.AttachmentsTruncated = extractAttachmentNodes(g.Attachments)
	out.Documents, out.DocumentsTruncated = extractDocumentNodes(g.Documents)
	if g.Parent != nil && (strings.TrimSpace(g.Parent.ID) != "" || strings.TrimSpace(g.Parent.Identifier) != "") {
		directParent := g.Parent.toRelatedIssue(RelationParent)
		directParent.Comments = nil
		directParent.Attachments = nil
		directParent.Documents = nil
		out.Issue.Parent = &directParent
	}
	if g.Children != nil {
		out.Issue.ChildCount = len(g.Children.Nodes)
	}
	out.Parent, out.Epic = resolveParentAndEpic(g.Parent)
	propagateAncestorTruncation(&out, out.Parent, out.Epic)
	out.Related = collectIssueRelations(out.Issue, g.Relations, g.InverseRelations)
	out.Issue.Blocks, out.Issue.BlockedBy = splitBlockingRelations(out.Issue, g.Relations, g.InverseRelations)
	return out
}

func extractAttachmentNodes(conn *gqlAttachmentConnection) ([]IssueAttachment, bool) {
	if conn == nil {
		return nil, false
	}
	var items []IssueAttachment
	if len(conn.Nodes) > 0 {
		items = slices.Clone(conn.Nodes)
	}
	return items, conn.PageInfo != nil && conn.PageInfo.HasNextPage
}

func extractDocumentNodes(conn *gqlDocumentConnection) ([]LinearDocument, bool) {
	if conn == nil {
		return nil, false
	}
	var items []LinearDocument
	if len(conn.Nodes) > 0 {
		items = slices.Clone(conn.Nodes)
	}
	return items, conn.PageInfo != nil && conn.PageInfo.HasNextPage
}

func propagateAncestorTruncation(out *IssueContext, ancestors ...*RelatedIssue) {
	for _, anc := range ancestors {
		if anc == nil {
			continue
		}
		out.AttachmentsTruncated = out.AttachmentsTruncated || anc.AttachmentsTruncated
		out.DocumentsTruncated = out.DocumentsTruncated || anc.DocumentsTruncated
	}
}

func resolveParentAndEpic(parent *gqlParentIssue) (*RelatedIssue, *RelatedIssue) {
	if parent == nil || (strings.TrimSpace(parent.ID) == "" && strings.TrimSpace(parent.Identifier) == "") {
		return nil, nil
	}
	if parent.Parent != nil && (strings.TrimSpace(parent.Parent.ID) != "" || strings.TrimSpace(parent.Parent.Identifier) != "") {
		p := parent.toRelatedIssue(RelationParent)
		e := parent.Parent.toRelatedIssue(RelationEpic)
		return &p, &e
	}
	if parent.hasLabel("epic") {
		e := parent.toRelatedIssue(RelationEpic)
		return nil, &e
	}
	p := parent.toRelatedIssue(RelationParent)
	return &p, nil
}

func (p gqlParentIssue) hasLabel(name string) bool {
	if p.Labels == nil {
		return false
	}
	want := strings.TrimSpace(name)
	return slices.ContainsFunc(p.Labels.Nodes, func(l IssueLabel) bool {
		return strings.EqualFold(strings.TrimSpace(l.Name), want)
	})
}

func (p gqlParentIssue) toRelatedIssue(kind string) RelatedIssue {
	rel := RelatedIssue{
		ID:           p.ID,
		Identifier:   p.Identifier,
		Title:        p.Title,
		Description:  p.Description,
		URL:          p.URL,
		State:        p.State,
		RelationKind: kind,
	}
	if p.Labels != nil && len(p.Labels.Nodes) > 0 {
		rel.Labels = slices.Clone(p.Labels.Nodes)
	}
	if p.Comments != nil && len(p.Comments.Nodes) > 0 {
		rel.Comments = sortCommentsChronologically(p.Comments.Nodes)
	}
	if p.Attachments != nil {
		if len(p.Attachments.Nodes) > 0 {
			rel.Attachments = slices.Clone(p.Attachments.Nodes)
		}
		if p.Attachments.PageInfo != nil && p.Attachments.PageInfo.HasNextPage {
			rel.AttachmentsTruncated = true
		}
	}
	if p.Documents != nil {
		if len(p.Documents.Nodes) > 0 {
			rel.Documents = slices.Clone(p.Documents.Nodes)
		}
		if p.Documents.PageInfo != nil && p.Documents.PageInfo.HasNextPage {
			rel.DocumentsTruncated = true
		}
	}
	return rel
}

func collectIssueRelations(
	self Issue,
	outbound *gqlRelationConnection,
	inbound *gqlRelationConnection,
) []RelatedIssue {
	var related []RelatedIssue
	seen := make(map[string]struct{})
	appendNode := func(target *gqlLinkedIssue, kind string) {
		if target == nil || kind == "" {
			return
		}
		keyID := cmp.Or(strings.TrimSpace(target.Identifier), strings.TrimSpace(target.ID))
		if keyID == "" {
			return
		}
		if strings.EqualFold(keyID, strings.TrimSpace(self.Identifier)) || (self.ID != "" && target.ID == self.ID) {
			return
		}
		dedupKey := strings.ToUpper(keyID) + "|" + kind
		if _, dup := seen[dedupKey]; dup {
			return
		}
		seen[dedupKey] = struct{}{}
		related = append(related, linkedIssueToRelated(target, kind))
	}

	if outbound != nil {
		for _, node := range outbound.Nodes {
			appendNode(node.RelatedIssue, normalizeRelationKind(node.Type, false))
		}
	}
	if inbound != nil {
		for _, node := range inbound.Nodes {
			appendNode(node.Issue, normalizeRelationKind(node.Type, true))
		}
	}

	slices.SortStableFunc(related, func(a, b RelatedIssue) int {
		if c := cmp.Compare(relationSortOrder(a.RelationKind), relationSortOrder(b.RelationKind)); c != 0 {
			return c
		}
		return strings.Compare(strings.ToUpper(a.Identifier), strings.ToUpper(b.Identifier))
	})
	return related
}

func linkedIssueToRelated(target *gqlLinkedIssue, kind string) RelatedIssue {
	rel := RelatedIssue{
		ID:           target.ID,
		Identifier:   target.Identifier,
		Title:        target.Title,
		Description:  target.Description,
		URL:          target.URL,
		State:        target.State,
		RelationKind: kind,
	}
	if target.Comments != nil && len(target.Comments.Nodes) > 0 {
		rel.Comments = sortCommentsChronologically(target.Comments.Nodes)
	}
	return rel
}

func normalizeRelationKind(rawType string, inverse bool) string {
	t := strings.ToLower(strings.TrimSpace(rawType))
	if t == "" {
		return ""
	}
	switch t {
	case "blocks":
		if inverse {
			return RelationBlockedBy
		}
		return RelationBlocks
	case "blocked_by", "blockedby":
		if inverse {
			return RelationBlocks
		}
		return RelationBlockedBy
	case "related":
		return RelationRelated
	case "duplicate":
		if inverse {
			return RelationDuplicatedBy
		}
		return RelationDuplicates
	default:
		if inverse {
			return "inverse_" + t
		}
		return t
	}
}

func relationSortOrder(kind string) int {
	switch kind {
	case RelationEpic:
		return 0
	case RelationParent:
		return 1
	case RelationBlockedBy:
		return 2
	case RelationBlocks:
		return 3
	case RelationRelated:
		return 4
	case RelationDuplicates:
		return 5
	case RelationDuplicatedBy:
		return 6
	default:
		return 7
	}
}

func sortCommentsChronologically(comments []Comment) []Comment {
	ordered := slices.Clone(comments)
	slices.SortStableFunc(ordered, func(a, b Comment) int {
		return strings.Compare(a.CreatedAt, b.CreatedAt)
	})
	return ordered
}
