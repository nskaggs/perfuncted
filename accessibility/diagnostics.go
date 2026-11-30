package accessibility

import (
	"context"
	"fmt"
	"strings"
)

// Candidate is compact context for a successful, rejected, ambiguous, or
// missing semantic match. It deliberately reuses snapshot data rather than
// issuing another unbounded tree walk.
type Candidate struct {
	ID         NodeID              `json:"id"`
	Role       string              `json:"role,omitempty"`
	Name       string              `json:"name,omitempty"`
	States     []string            `json:"states,omitempty"`
	Actions    []Action            `json:"actions,omitempty"`
	Bounds     Rect                `json:"bounds"`
	HasBounds  bool                `json:"hasBounds"`
	Visible    bool                `json:"visible"`
	Showing    bool                `json:"showing"`
	Enabled    bool                `json:"enabled"`
	Breadcrumb []string            `json:"breadcrumb,omitempty"`
	Relations  map[string][]NodeID `json:"relations,omitempty"`
	Rejection  string              `json:"rejection,omitempty"`
}

// MatchError carries machine-readable candidate context while preserving
// errors.Is checks against ErrNotFound or ErrAmbiguous.
type MatchError struct {
	Operation  string      `json:"operation"`
	Err        error       `json:"-"`
	Candidates []Candidate `json:"candidates,omitempty"`
}

func (e *MatchError) Error() string {
	if e == nil || e.Err == nil && e.Operation == "" {
		return "accessibility: match failed"
	}
	if e.Err == nil {
		return fmt.Sprintf("accessibility: %s: match failed", e.Operation)
	}
	if e.Operation == "" {
		return e.Err.Error()
	}
	return fmt.Sprintf("accessibility: %s: %v", e.Operation, e.Err)
}

func (e *MatchError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// OutlineOptions bounds the derived semantic outline.
type OutlineOptions struct {
	MaxDepth int `json:"maxDepth,omitempty"`
	MaxNodes int `json:"maxNodes,omitempty"`
}

func (o OutlineOptions) normalized() OutlineOptions {
	if o.MaxDepth <= 0 || o.MaxDepth > absMaxDepth {
		o.MaxDepth = 8
	}
	if o.MaxNodes <= 0 || o.MaxNodes > absMaxNodes {
		o.MaxNodes = 512
	}
	return o
}

// OutlineNode is a compact, hierarchical view derived from Snapshot.
type OutlineNode struct {
	ID        NodeID        `json:"id"`
	Role      string        `json:"role,omitempty"`
	Name      string        `json:"name,omitempty"`
	Text      string        `json:"text,omitempty"`
	States    []string      `json:"states,omitempty"`
	Actions   []Action      `json:"actions,omitempty"`
	Bounds    Rect          `json:"bounds"`
	HasBounds bool          `json:"hasBounds"`
	Children  []OutlineNode `json:"children,omitempty"`
}

// Outline is the bounded semantic view and retains snapshot generation and
// warnings so callers can reason about freshness and partial results.
type Outline struct {
	Root           OutlineNode `json:"root"`
	Generation     uint64      `json:"generation"`
	Truncated      bool        `json:"truncated"`
	ProviderErrors int         `json:"providerErrors,omitempty"`
	Warnings       []string    `json:"warnings,omitempty"`
}

// BuildOutline derives a compact semantic outline without introducing a
// second accessibility model.
func BuildOutline(snapshot Snapshot, options OutlineOptions) Outline {
	options = options.normalized()
	byID := make(map[NodeID]Node, len(snapshot.Nodes))
	for _, node := range snapshot.Nodes {
		byID[node.ID] = node
	}
	out := Outline{
		Generation: snapshot.Generation, Truncated: snapshot.Truncated,
		ProviderErrors: snapshot.ProviderErrors, Warnings: append([]string(nil), snapshot.Warnings...),
	}
	// A provider may publish cyclic or incomplete child links. Keep only the
	// current ancestry, allowing legitimate shared references in other branches.
	ancestors := make(map[NodeID]struct{}, min(options.MaxDepth+1, len(byID)))
	var walk func(NodeID, int) OutlineNode
	count := 0
	walk = func(id NodeID, depth int) OutlineNode {
		node := byID[id]
		count++
		ancestors[id] = struct{}{}
		defer delete(ancestors, id)
		result := OutlineNode{ID: node.ID, Role: node.Role, Name: node.Name, Text: node.Text, States: append([]string(nil), node.States...), Actions: append([]Action(nil), node.Actions...), Bounds: node.Bounds, HasBounds: node.HasBounds}
		if depth >= options.MaxDepth {
			if len(node.Children) > 0 {
				out.Truncated = true
			}
			return result
		}
		for _, child := range node.Children {
			if count >= options.MaxNodes {
				out.Truncated = true
				break
			}
			if _, ok := byID[child]; !ok {
				out.Truncated = true
				continue
			}
			if _, cycle := ancestors[child]; cycle {
				out.Truncated = true
				continue
			}
			result.Children = append(result.Children, walk(child, depth+1))
		}
		return result
	}
	if snapshot.Root.ID.valid() {
		if _, ok := byID[snapshot.Root.ID]; ok {
			out.Root = walk(snapshot.Root.ID, 0)
		} else {
			out.Truncated = true
		}
	}
	return out
}

// CandidatesForQuery returns bounded contextual candidates from an existing
// snapshot. Successful ordinary queries do not pay this diagnostic cost.
func CandidatesForQuery(snapshot Snapshot, query Query, limit int) []Candidate {
	if limit <= 0 || limit > 128 {
		limit = 32
	}
	byID := make(map[NodeID]Node, len(snapshot.Nodes))
	for _, node := range snapshot.Nodes {
		byID[node.ID] = node
	}
	// Normalize the query once rather than once for every candidate node.
	query.Name = strings.ToLower(query.Name)
	query.NameExact = strings.ToLower(query.NameExact)
	query.Role = strings.ToLower(query.Role)
	query.RoleExact = strings.ToLower(query.RoleExact)
	query.Text = strings.ToLower(query.Text)
	result := make([]Candidate, 0, min(limit, len(snapshot.Nodes)))
	for _, node := range snapshot.Nodes {
		if !candidateNearQuery(node, query) {
			continue
		}
		candidate := candidateFromNode(node)
		// Provider parent links can be cyclic or self-referential. Never
		// let a diagnostic candidate walk spin indefinitely on a bad tree.
		seen := map[NodeID]struct{}{node.ID: {}}
		for parent := node.Parent; parent.valid(); {
			if _, repeated := seen[parent]; repeated {
				break
			}
			seen[parent] = struct{}{}
			ancestor, ok := byID[parent]
			if !ok {
				break
			}
			label := strings.TrimSpace(ancestor.Role)
			if ancestor.Name != "" {
				label += ": " + ancestor.Name
			}
			if label != "" {
				candidate.Breadcrumb = append(candidate.Breadcrumb, label)
			}
			parent = ancestor.Parent
		}
		// Parent links were visited closest-first; expose root-first labels
		// without repeatedly copying the growing breadcrumb slice.
		for left, right := 0, len(candidate.Breadcrumb)-1; left < right; left, right = left+1, right-1 {
			candidate.Breadcrumb[left], candidate.Breadcrumb[right] = candidate.Breadcrumb[right], candidate.Breadcrumb[left]
		}
		result = append(result, candidate)
		if len(result) >= limit {
			break
		}
	}
	return result
}

func candidateNearQuery(node Node, query Query) bool {
	// With state/attribute-only queries there is no text discriminator:
	// report bounded nearby candidates instead of suppressing all diagnostics.
	if query.Name == "" && query.Role == "" && query.NameExact == "" && query.RoleExact == "" && query.Text == "" {
		return true
	}
	return (query.Name != "" && strings.Contains(strings.ToLower(node.Name), query.Name)) ||
		(query.Role != "" && strings.Contains(strings.ToLower(node.Role), query.Role)) ||
		(query.NameExact != "" && strings.Contains(strings.ToLower(node.Name), query.NameExact)) ||
		(query.RoleExact != "" && strings.Contains(strings.ToLower(node.Role), query.RoleExact)) ||
		(query.Text != "" && strings.Contains(strings.ToLower(node.Text), query.Text))
}

func candidateFromNode(node Node) Candidate {
	// Candidate is a mutable response independent from the source snapshot.
	// Clone both map entries and their slices: copying only the map would
	// still let consumers overwrite or extend cached provider relations.
	var relations map[string][]NodeID
	if node.Relations != nil {
		relations = make(map[string][]NodeID, len(node.Relations))
		for name, targets := range node.Relations {
			relations[name] = append([]NodeID(nil), targets...)
		}
	}
	return Candidate{ID: node.ID, Role: node.Role, Name: node.Name, States: append([]string(nil), node.States...), Actions: append([]Action(nil), node.Actions...), Bounds: node.Bounds, HasBounds: node.HasBounds, Visible: node.Visible, Showing: node.Showing, Enabled: node.Enabled, Relations: relations}
}

// Outline captures an existing scoped snapshot through the native backend.
func (b *dbusBackend) Outline(ctx context.Context, root NodeID, snapshotOptions SnapshotOptions, outlineOptions OutlineOptions) (Outline, error) {
	snapshot, err := b.Snapshot(ctx, root, snapshotOptions)
	if err != nil {
		return Outline{}, err
	}
	return BuildOutline(snapshot, outlineOptions), nil
}

var _ interface {
	Outline(context.Context, NodeID, SnapshotOptions, OutlineOptions) (Outline, error)
} = (*dbusBackend)(nil)
