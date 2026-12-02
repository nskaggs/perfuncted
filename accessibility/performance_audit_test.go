package accessibility

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// The reference scans the supplied graph directly. It deliberately does not use
// production selector helpers or the indexes and scratch storage under test.
func referencePerformanceFilter(snapshot Snapshot, selector Selector) []Node {
	lookup := func(id NodeID) (Node, bool) {
		for i := len(snapshot.Nodes) - 1; i >= 0; i-- {
			if snapshot.Nodes[i].ID == id {
				return snapshot.Nodes[i], true
			}
		}
		return Node{}, false
	}
	labelContains := func(id NodeID, want string) bool {
		label, ok := lookup(id)
		return ok && (strings.Contains(strings.ToLower(label.Name), want) || strings.Contains(strings.ToLower(label.Text), want))
	}
	result := make([]Node, 0)
	for _, node := range snapshot.Nodes {
		if !referencePerformanceNode(node, selector) {
			continue
		}
		if want := strings.ToLower(strings.TrimSpace(selector.Label)); want != "" {
			found := false
			for _, id := range node.Relations["labelled-by"] {
				if id != node.ID && labelContains(id, want) {
					found = true
				}
			}
			for _, label := range snapshot.Nodes {
				if label.ID != node.ID && slices.Contains(label.Relations["label-for"], node.ID) && labelContains(label.ID, want) {
					found = true
				}
			}
			if !found {
				continue
			}
		}
		parent, valid := node.Parent, true
		visited := []NodeID{node.ID}
		for _, ancestor := range selector.Ancestors {
			found := false
			for parent.valid() {
				if slices.Contains(visited, parent) {
					break
				}
				visited = append(visited, parent)
				candidate, ok := lookup(parent)
				if !ok {
					break
				}
				parent = candidate.Parent
				if referencePerformanceNode(candidate, Selector{Role: ancestor.Role, Name: ancestor.Name}) {
					found = true
					break
				}
			}
			if !found {
				valid = false
				break
			}
		}
		if valid {
			result = append(result, node)
		}
	}
	return result
}

func referencePerformanceNode(node Node, selector Selector) bool {
	if selector.NameExact != "" && !strings.EqualFold(node.Name, selector.NameExact) {
		return false
	}
	if selector.RoleExact != "" && !strings.EqualFold(node.Role, selector.RoleExact) {
		return false
	}
	for _, field := range [][2]string{{node.Name, selector.Name}, {node.Role, selector.Role}, {node.Text, selector.Text}} {
		want := strings.ToLower(strings.TrimSpace(field[1]))
		if want != "" && !strings.Contains(strings.ToLower(field[0]), want) {
			return false
		}
	}
	for _, want := range selector.States {
		found := false
		for _, state := range node.States {
			found = found || strings.EqualFold(state, strings.TrimSpace(want))
		}
		if !found {
			return false
		}
	}
	for key, want := range selector.Attributes {
		found := false
		for haveKey, haveValue := range node.Attributes {
			if strings.EqualFold(haveKey, key) {
				found = strings.EqualFold(haveValue, want)
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func performanceSelectorFixture() Snapshot {
	id := func(path string) NodeID {
		return NodeID{BusName: "org.test.Performance", ObjectPath: path, Generation: 3, Incarnation: 1}
	}
	root, group, first, second, label := id("/root"), id("/group"), id("/first"), id("/second"), id("/label")
	nodes := []Node{
		{ID: root, Role: "application", Name: "Editor"},
		{ID: group, Parent: root, Role: "group", Name: "Compose"},
		{ID: first, Parent: group, Role: "entry", Name: "ſ", Text: "Σ ς K", States: []string{"enabled", "showing"}, Attributes: map[string]string{"Kind": "Entry"}, Relations: map[string][]NodeID{"labelled-by": {label}}},
		{ID: second, Parent: group, Role: "entry", Name: "S", Text: "invalid \xff text", States: []string{"enabled"}, Attributes: map[string]string{"Kind": "Entry"}},
		{ID: label, Parent: group, Role: "label", Name: "KEY", Text: "Address", Relations: map[string][]NodeID{"label-for": {second, first}}},
	}
	return Snapshot{Root: nodes[0], Nodes: nodes}
}

func TestPerformanceSelectorMatchesIndependentGraphReference(t *testing.T) {
	selectors := []Selector{
		{}, {Name: " S "}, {NameExact: "S"}, {Role: " ENTRY "},
		{RoleExact: "ENTRY"}, {RoleExact: " ENTRY "}, {Text: " Σ "}, {Text: "\xff"},
		{Role: "entry", States: []string{" ENABLED "}, Attributes: map[string]string{"kind": "ENTRY"}},
		{Label: " key "}, {Label: " ADDRESS "}, {Label: " \t "},
		{Role: "entry", Ancestors: []AncestorSelector{{Role: " GROUP ", Name: " COMPOSE "}}},
		{Role: "entry", Ancestors: []AncestorSelector{{Name: "compose"}, {Role: "application"}}},
		{Role: "entry", Ancestors: []AncestorSelector{{Name: "compose"}, {Name: "compose"}}},
	}
	for _, variant := range []string{"ordinary", "parent-cycle", "missing-parent", "duplicate-label-id", "self-label"} {
		t.Run(variant, func(t *testing.T) {
			snapshot := performanceSelectorFixture()
			switch variant {
			case "parent-cycle":
				snapshot.Nodes[1].Parent = snapshot.Nodes[2].ID
			case "missing-parent":
				snapshot.Nodes[1].Parent.ObjectPath = "/missing"
			case "duplicate-label-id":
				duplicate := snapshot.Nodes[4]
				duplicate.Name, duplicate.Text = "Replacement", ""
				duplicate.Relations = nil
				snapshot.Nodes = append(snapshot.Nodes, duplicate)
			case "self-label":
				snapshot.Nodes[2].Relations = map[string][]NodeID{"labelled-by": {snapshot.Nodes[2].ID}, "label-for": {snapshot.Nodes[2].ID}}
			}
			for _, selector := range selectors {
				before := selector
				before.Ancestors = slices.Clone(selector.Ancestors)
				want := referencePerformanceFilter(snapshot, selector)
				got := FilterSnapshotSelector(snapshot, selector)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("selector %#v: got %#v, want %#v", selector, got, want)
				}
				if !reflect.DeepEqual(selector, before) {
					t.Fatalf("filter mutated caller selector: got %#v, want %#v", selector, before)
				}
			}
		})
	}
}

func TestSelectorLoweredSubstringMatchesStandardLibrary(t *testing.T) {
	for _, text := range []string{
		"", "DoCUMENT 42", "Line\x00END", "Σ ς K", "İSTANBUL", "Invalid \xff TEXT", "invalid \xff text",
		strings.Repeat("A", 127), strings.Repeat("A", 128), strings.Repeat("A", 129),
		strings.Repeat("X", 127) + "İ",
	} {
		for _, query := range []string{"", "document", "42", "\x00end", "σ", "ς", "k", "istanbul", "\xff", "\ufffd", "aa", "xi", "missing"} {
			want := strings.Contains(strings.ToLower(text), query)
			if got := containsLowered(text, query); got != want {
				t.Fatalf("containsLowered(%q, %q) = %t, want %t", text, query, got, want)
			}
		}
	}
}

func performanceCacheCloneFixture() Snapshot {
	node := func(path string) Node {
		id := NodeID{BusName: "org.test.Clone", ObjectPath: path, Generation: 4, Incarnation: 1}
		return Node{
			ID: id, Name: path,
			Interfaces: []string{"Accessible"}, States: []string{"enabled"}, Warnings: []string{"warning"},
			Children: []NodeID{id}, Actions: []Action{{Name: "activate"}},
			Attributes: map[string]string{"kind": path},
			Relations:  map[string][]NodeID{"labelled-by": {id}, "empty": {}},
			Value:      &ValueInfo{Current: 1}, Selection: &SelectionInfo{SelectedChildCount: 2},
			Table: &TableInfo{Rows: 3}, Document: &DocumentInfo{Locale: "en"},
		}
	}
	nodes := []Node{node("/first"), node("/second"), {
		Interfaces: []string{}, States: []string{}, Warnings: []string{}, Children: []NodeID{}, Actions: []Action{},
		Attributes: map[string]string{}, Relations: map[string][]NodeID{"empty": {}},
	}}
	return Snapshot{Root: nodes[0], Nodes: nodes, Warnings: []string{"snapshot warning"}, TruncationReasons: []string{"limit"}, Generation: 4, Source: "test", CapturedAt: time.Unix(1, 0)}
}

func mutatePerformanceCloneNode(node *Node) {
	node.Interfaces[0] = "changed"
	node.States[0] = "changed"
	node.Warnings[0] = "changed"
	node.Children[0].ObjectPath = "/changed"
	node.Actions[0].Name = "changed"
	node.Attributes["kind"] = "changed"
	node.Relations["labelled-by"][0].ObjectPath = "/changed"
	node.Value.Current = 9
	node.Selection.SelectedChildCount = 9
	node.Table.Rows = 9
	node.Document.Locale = "changed"
	node.Interfaces = append(node.Interfaces, "appended")
	node.States = append(node.States, "appended")
	node.Warnings = append(node.Warnings, "appended")
	node.Children = append(node.Children, NodeID{ObjectPath: "/appended"})
	node.Actions = append(node.Actions, Action{Name: "appended"})
	node.Relations["labelled-by"] = append(node.Relations["labelled-by"], NodeID{ObjectPath: "/appended"})
}

func TestPerformanceCacheClonePreservesValuesAndOwnership(t *testing.T) {
	original := performanceCacheCloneFixture()
	want := referencePerformanceCacheClone(original)
	got := cloneSnapshot(original)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("cache clone changed values or empty representations: got %#v, want %#v", got, want)
	}
	mutatePerformanceCloneNode(&got.Nodes[0])
	got.Warnings[0] = "changed"
	got.TruncationReasons[0] = "changed"
	if !reflect.DeepEqual(original, performanceCacheCloneFixture()) {
		t.Fatal("cache clone leaked mutation into the source")
	}
	if !reflect.DeepEqual(got.Nodes[1:], want.Nodes[1:]) {
		t.Fatal("appending to a cloned node overwrote a neighboring node")
	}
}

func TestPerformanceCacheCloneRootOnlyOwnsMetadata(t *testing.T) {
	for _, emptyNodes := range [][]Node{nil, {}} {
		original := performanceCacheCloneFixture()
		original.Nodes = emptyNodes
		want := referencePerformanceCacheClone(original)
		got := cloneSnapshot(original)
		if !reflect.DeepEqual(got, want) {
			t.Fatal("root-only clone changed values or empty representations")
		}
		mutatePerformanceCloneNode(&got.Root)
		expected := performanceCacheCloneFixture()
		expected.Nodes = emptyNodes
		if !reflect.DeepEqual(original, expected) {
			t.Fatal("root-only clone leaked mutation into its source")
		}
	}
}

// This is the pre-optimization per-node copier, retained as a value oracle.
func referencePerformanceCacheClone(in Snapshot) Snapshot {
	out := in
	out.Nodes = append([]Node(nil), in.Nodes...)
	out.TruncationReasons = append([]string(nil), in.TruncationReasons...)
	out.Warnings = append([]string(nil), in.Warnings...)
	for i := range out.Nodes {
		out.Nodes[i].Interfaces = append([]string(nil), in.Nodes[i].Interfaces...)
		out.Nodes[i].States = append([]string(nil), in.Nodes[i].States...)
		out.Nodes[i].Children = append([]NodeID(nil), in.Nodes[i].Children...)
		out.Nodes[i].Warnings = append([]string(nil), in.Nodes[i].Warnings...)
		out.Nodes[i].Actions = append([]Action(nil), in.Nodes[i].Actions...)
		if in.Nodes[i].Value != nil {
			value := *in.Nodes[i].Value
			out.Nodes[i].Value = &value
		}
		if in.Nodes[i].Selection != nil {
			selection := *in.Nodes[i].Selection
			out.Nodes[i].Selection = &selection
		}
		if in.Nodes[i].Table != nil {
			table := *in.Nodes[i].Table
			out.Nodes[i].Table = &table
		}
		if in.Nodes[i].Document != nil {
			document := *in.Nodes[i].Document
			out.Nodes[i].Document = &document
		}
		if in.Nodes[i].Relations != nil {
			out.Nodes[i].Relations = make(map[string][]NodeID, len(in.Nodes[i].Relations))
			for key, values := range in.Nodes[i].Relations {
				out.Nodes[i].Relations[key] = append([]NodeID(nil), values...)
			}
		}
		if in.Nodes[i].Attributes != nil {
			out.Nodes[i].Attributes = make(map[string]string, len(in.Nodes[i].Attributes))
			for key, value := range in.Nodes[i].Attributes {
				out.Nodes[i].Attributes[key] = value
			}
		}
	}
	if len(out.Nodes) > 0 {
		out.Root = out.Nodes[0]
	}
	return out
}
