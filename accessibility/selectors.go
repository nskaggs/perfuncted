package accessibility

// Button selects a button by its case-insensitive accessible name substring.
func Button(name string) Selector { return Selector{Role: "button", Name: name} }

// Named selects an accessible object by its case-insensitive name substring.
func Named(name string) Selector { return Selector{Name: name} }
