package accessibility

// Button selects a button by its case-insensitive accessible name substring.
func Button(name string) Selector { return Selector{Role: "button", Name: name} }

// Named selects an accessible object by its case-insensitive name substring.
func Named(name string) Selector { return Selector{Name: name} }

// Selector returns the equivalent semantic selector without copying its slices
// or maps. It preserves every constraint in the query.
func (q Query) Selector() Selector {
	return Selector{
		Name: q.Name, Role: q.Role, NameExact: q.NameExact, RoleExact: q.RoleExact,
		Text: q.Text, States: q.States, Attributes: q.Attributes,
	}
}
