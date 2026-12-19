package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/nskaggs/perfuncted/v2/scripts/internal/cliname"

	"golang.org/x/tools/go/packages"
)

func uniq(xs []string) []string {
	m := map[string]bool{}
	out := []string{}
	for _, x := range xs {
		if x == "" {
			continue
		}
		if !m[x] {
			m[x] = true
			out = append(out, x)
		}
	}
	slices.Sort(out)
	return out
}

var commonPrefixes = []string{
	"Mouse", "Key", "Grab", "Find", "WaitFor", "Wait", "Get", "Set", "List", "Active", "Activate", "Press", "Scroll", "Close", "Pointer",
}

func candidatesFromMethod(name string) []string {
	c := []string{}
	c = append(c, cliname.Hyphenate(name))
	// plain lowercase
	c = append(c, strings.ToLower(name))

	// try stripping common prefixes
	for _, p := range commonPrefixes {
		if strings.HasPrefix(name, p) {
			// also allow the prefix itself as a candidate (e.g. ActiveTitle -> "active")
			c = append(c, strings.ToLower(p))
			s := strings.TrimPrefix(name, p)
			if s != "" {
				c = append(c, cliname.Hyphenate(s))
				c = append(c, strings.ToLower(s))
			}
		}
	}

	// special-case Hash suffix -> allow plain "hash"
	if strings.HasSuffix(name, "Hash") {
		c = append(c, "hash")
		base := strings.TrimSuffix(name, "Hash")
		c = append(c, cliname.Hyphenate(base))
	}

	return uniq(c)
}

func methodsForType(pkg *packages.Package, typeName string) ([]string, error) {
	methods, err := cliname.ExportedMethods(pkg.Types, typeName)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(methods))
	for _, method := range methods {
		names = append(names, method.Name())
	}
	return names, nil
}

// manualCLIAPIMethods records intentional, hand-written CLI names that do not
// follow the generic Go method-to-command convention. Each binding is checked
// in both directions. The "desktop" CLI is a view of WindowBundle.
var manualCLIAPIMethods = map[string]map[string][]string{
	"screen": {
		"hash":   {"GrabFullHash", "GrabRegionHash"},
		"pixels": {"Grab", "GetMultiplePixels"},
	},
	"screenshot": {"screenshot": {"Capture", "CaptureRegion", "CaptureWindow", "CaptureWindowTo", "CaptureWindowBackground", "CaptureWindowBackgroundTo"}},
	"wait": {
		"hash":           {"WaitFor"},
		"change":         {"WaitForChange"},
		"stable":         {"WaitForNoChange", "WaitForNoChangeFrom"},
		"visible-change": {"WaitForNoChange"},
		"settle":         {"WaitForSettle"},
		"match":          {"ScanFor"},
		"predicate":      {"WaitForFn"},
	},
	"find": {"text": {"FindText"}, "image": {"FindTemplate", "FindTemplates"}, "color": {"FindColor"}},
	"window": {
		"active":      {"List", "ActiveTitle"},
		"geometry":    {"GeometryByID"},
		"set-desktop": {"SetWindowDesktopByID"},
		"keep-above":  {"SetKeepAboveByID"},
		"keep-below":  {"SetKeepBelowByID"},
		"shade":       {"SetShadeByID"},
		"tile":        {"TileWindowByID"},
		"float":       {"FloatWindowByID"},
	},
	"desktop": {"list": {"ListDesktops"}, "switch": {"SwitchDesktop"}},
	"input": {
		"on-output": {"DispatchX11Output"},
		"session":   {"ReleaseHeldInput"},
		"move":      {"MouseMove", "MouseMoveSmooth", "MouseMoveBy"},
		"keydown":   {"KeyDown"},
		"keyup":     {"KeyUp"},
		"mousedown": {"MouseDown"},
		"mouseup":   {"MouseUp"},
		"click":     {"Click", "ClickCenter", "DoubleClick", "ClickCurrent"},
		"drag":      {"DragAndDrop", "DragAndDropSmooth", "DragAndDropWithButton"},
		"key":       {"SendKeys"},
		"type":      {"Type"},
		"cursor":    {"ObservePointer", "PointerLocation", "PointerCoordinateSpace"},
	},
}

func mappedBundleGroup(cliGroup string) string {
	switch cliGroup {
	case "desktop":
		return "window"
	case "find", "wait", "screenshot":
		return "screen"
	default:
		return cliGroup
	}
}

func skipMethodForCLISync(name string) bool {
	if strings.HasSuffix(name, "Context") || name == "WithTimeout" || name == "Close" {
		return true
	}
	switch name {
	case "FindColor",
		"FindTemplate",
		"FindTemplates",
		"GetMultiplePixels",
		"IterateWindows",
		"LocateExact",
		"ScanFor",
		"WaitFor",
		"WaitForChange",
		"WaitForFn",
		"WaitForSettle",
		"WaitForWindow",
		"Wait",
		"Sync":
		return true
	default:
		return false
	}
}

func main() {
	os.Exit(verifyGeneratedCLI("."))
}

// verifyGeneratedCLI checks the current command tree without requiring
// generated reference files in the source checkout.
func verifyGeneratedCLI(moduleDir string) int {
	docsDir, err := os.MkdirTemp("", "perfuncted-cli-docs-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "creating command reference directory:", err)
		return 2
	}
	defer func() { _ = os.RemoveAll(docsDir) }()

	cmd := exec.Command("go", "run", "./cmd/pf", "docs", "--dir", docsDir)
	cmd.Dir = moduleDir
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "generating command reference:", err)
		return 2
	}
	return verifyCLISync(moduleDir, docsDir)
}

// verifyCLISync checks the actual exported bundle API against generated CLI
// documentation. It returns the command exit status, enabling end-to-end
// verification without terminating the test runner.
func verifyCLISync(moduleDir, docsDir string) int { //nolint:gocyclo
	// map CLI group -> perfuncted bundle type
	bundleTypes := map[string]string{
		"screen":    "ScreenBundle",
		"input":     "InputBundle",
		"window":    "WindowBundle",
		"clipboard": "ClipboardBundle",
	}

	cfg := &packages.Config{Mode: packages.NeedName | packages.NeedTypes, Dir: moduleDir}
	pkgs, err := packages.Load(cfg, "./...")
	if err != nil {
		fmt.Fprintln(os.Stderr, "loading packages:", err)
		return 2
	}

	var perfPkg *packages.Package
	for _, p := range pkgs {
		if p.PkgPath == "github.com/nskaggs/perfuncted/v2" {
			perfPkg = p
			break
		}
	}
	if perfPkg == nil {
		fmt.Fprintln(os.Stderr, "could not find perfuncted package in module")
		return 2
	}

	methods := map[string][]string{}
	for grp, tname := range bundleTypes {
		m, methodErr := methodsForType(perfPkg, tname)
		if methodErr != nil {
			// The verifier must not accept absent API groups as an empty
			// contract, even when their CLI documentation is also missing.
			fmt.Fprintln(os.Stderr, "loading bundle API:", methodErr)
			return 2
		}
		methods[grp] = m
	}

	// collect docs-cli commands
	docsFiles, err := filepath.Glob(filepath.Join(docsDir, "pf_*.md"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "globbing docs-cli:", err)
		return 2
	}
	docs := map[string]map[string]bool{}
	re := regexp.MustCompile(`^pf_([a-z0-9-]+)_(.+)\.md$`)
	for _, f := range docsFiles {
		base := filepath.Base(f)
		if base == "pf.md" || strings.HasPrefix(base, "pf_completion") || base == "pf_docs.md" {
			continue
		}
		command := strings.TrimSuffix(strings.TrimPrefix(base, "pf_"), ".md")
		inputCommand := strings.ReplaceAll(command, "_", "-")
		switch command {
		case "type", "key", "cursor", "click", "move", "drag",
			"scroll_up", "scroll_down", "scroll_left", "scroll_right":
			if docs["input"] == nil {
				docs["input"] = map[string]bool{}
			}
			docs["input"][inputCommand] = true
			continue
		case "screenshot":
			docs["screenshot"] = map[string]bool{"screenshot": true}
			continue
		}
		m := re.FindStringSubmatch(base)
		if m == nil {
			// skip pf_input.md and other group pages
			continue
		}
		grp := m[1]
		// doc files use underscores for multi-word commands (e.g. pf_input_scroll_right.md).
		// Normalize to hyphens so it matches candidatesFromMethod output.
		cmd := strings.ReplaceAll(m[2], "_", "-")
		if grp == "clipboard" && cmd == "selection" {
			cmd = "get-primary"
		}
		if docs[grp] == nil {
			docs[grp] = map[string]bool{}
		}
		docs[grp][cmd] = true
	}

	// Whitelist expected discrepancies: manual CLI wrappers that use Context methods
	// These are valid CLI commands but use Context methods which are intentionally skipped
	// in the CLI/API sync check to focus on the autogenerated API surface.
	whitelist := map[string]map[string]bool{
		"window": {
			// Composite stable-ID commands have no one-to-one bundle methods.
			"activate":     true,
			"close":        true,
			"fullscreen":   true,
			"exists":       true,
			"iterate":      true,
			"maximize":     true,
			"minimize":     true,
			"move":         true,
			"resize":       true,
			"unfullscreen": true,
			"watch":        true,
			"wait":         true,
		},
		"screen": {
			"resolution": true,
			"watch":      true,
		},
		"input": {
			// The group is not an executable; hotkey-listen belongs to the separate
			// optional InputObservationBundle, checked explicitly above.
			"hotkey": true,
			// State queries use the optional InputObservationBundle rather than
			// the injection-only InputBundle methods.
			"state": true,
			// Coordinate verification and file-selection helpers compose multiple APIs.
			"select-file": true,
			"keydown":     true,
			"keyup":       true,
			"mousedown":   true,
			"mouseup":     true,
			"paste":       true, // Session.Paste composes clipboard and input.
		},
	}
	// Whitelist expected API-only methods that intentionally have no direct docs-cli command.
	apiOnlyWhitelist := map[string]map[string]bool{
		// Both profiles are selectable flags on existing move/drag-and-drop
		// commands, not separate CLI subcommands.
		"input": {"MouseMoveSmooth": true, "DragAndDropSmooth": true}, // profiles are flags
		"screen": {
			"GetPixel":                  true, // Single points use the GetMultiplePixels CLI path.
			"Capture":                   true,
			"CaptureRegion":             true,
			"CaptureWindow":             true,
			"CaptureWindowTo":           true,
			"CaptureWindowBackground":   true,
			"CaptureWindowBackgroundTo": true,
		},
		"window": {
			"Events":         true,
			"CursorPosition": true, // Exposed on top-level cursor --compositor.
			"Restore":        true,
			// Commands resolve stable IDs as part of a larger operation.
			"ResolveID":           true,
			"WithKWinCloseScript": true, // Composed by pf run; not a standalone operation.
			// pf run binds one authenticated workflow for exact-ID window actions.
			"WithKWinActionScript": true,
			"KWinActionScriptByID": true,
		},
	}

	missingInAPI := []string{}
	missingInCLI := []string{}

	// Check docs -> API: every docs command should map to at least one method candidate
	for grp, cmds := range docs {
		// Virtual-desktop subcommands belong to WindowBundle, even though
		// they have their own CLI command group.
		apiGrp := mappedBundleGroup(grp)
		if _, ok := bundleTypes[apiGrp]; !ok {
			continue
		}
		mset := map[string]bool{}
		for _, mn := range methods[apiGrp] {
			if skipMethodForCLISync(mn) {
				continue
			}
			for _, c := range candidatesFromMethod(mn) {
				mset[c] = true
			}
		}
		for cmd := range cmds {
			// The single observation API is intentionally nested under the
			// existing input CLI group, not the injection InputBundle.
			if grp == "input" && cmd == "hotkey-listen" {
				// Fixture modules may not define the optional observer.
				if perfPkg.Types.Scope().Lookup("InputObservationBundle") != nil {
					m, methodErr := methodsForType(perfPkg, "InputObservationBundle")
					if methodErr != nil || !slices.Contains(m, "Listen") {
						missingInAPI = append(missingInAPI, "docs-cli: input hotkey-listen (missing InputObservationBundle.Listen)")
					}
				}
				continue
			}
			if grp == "input" && cmd == "state" {
				if perfPkg.Types.Scope().Lookup("InputObservationBundle") != nil {
					m, methodErr := methodsForType(perfPkg, "InputObservationBundle")
					for _, required := range []string{"KeyState", "LockState", "MouseButtonState"} {
						if methodErr != nil || !slices.Contains(m, required) {
							missingInAPI = append(missingInAPI, "docs-cli: input state (missing InputObservationBundle."+required+")")
						}
					}
				}
				continue
			}
			if binding := manualCLIAPIMethods[grp][cmd]; len(binding) != 0 {
				for _, method := range binding {
					if !slices.Contains(methods[apiGrp], method) {
						missingInAPI = append(missingInAPI, fmt.Sprintf("docs-cli: %s %s (missing %s.%s)", grp, cmd, apiGrp, method))
					}
				}
				continue
			}
			// Skip whitelisted commands that are expected to not match
			if whitelist[grp] != nil && whitelist[grp][cmd] {
				continue
			}
			if !mset[cmd] {
				missingInAPI = append(missingInAPI, fmt.Sprintf("docs-cli: %s %s", grp, cmd))
			}
		}
	}

	// Check API -> docs: every exported method should have at least one docs command
	for grp, mlist := range methods {
		if _, ok := bundleTypes[grp]; !ok {
			continue
		}
		for _, mn := range mlist {
			if skipMethodForCLISync(mn) {
				continue
			}
			if apiOnlyWhitelist[grp] != nil && apiOnlyWhitelist[grp][mn] {
				continue
			}
			// Verify the matching nested CLI path, rather than exempting
			// the observation method from parity checks.

			ok := false
			for _, c := range candidatesFromMethod(mn) {
				if docs[grp] != nil && docs[grp][c] {
					ok = true
					break
				}
			}
			if !ok {
				// Require the actual command documentation on every manual
				// binding so removing either the API or CLI breaks this gate.
				for cliGrp, bindings := range manualCLIAPIMethods {
					if mappedBundleGroup(cliGrp) != grp {
						continue
					}
					for cmd, binding := range bindings {
						if slices.Contains(binding, mn) && docs[cliGrp][cmd] {
							ok = true
						}
					}
				}
			}
			if !ok {
				missingInCLI = append(missingInCLI, fmt.Sprintf("api-only: %s.%s", grp, mn))
			}
		}
	}

	// Only the real repository provides InputObservationBundle; legacy fixture
	// modules exercise other mapping rules without needing that capability.
	if perfPkg.Types.Scope().Lookup("InputObservationBundle") != nil {
		m, err := methodsForType(perfPkg, "InputObservationBundle")
		if err != nil || !slices.Contains(m, "Listen") || !docs["input"]["hotkey-listen"] {
			missingInCLI = append(missingInCLI, "api-only: input-observation.Listen (requires input hotkey listen)")
		}
		for _, required := range []string{"KeyState", "LockState", "MouseButtonState"} {
			if err != nil || !slices.Contains(m, required) || !docs["input"]["state"] {
				missingInCLI = append(missingInCLI, "api-only: input-observation."+required+" (requires input state)")
			}
		}
	}
	if len(missingInAPI) == 0 && len(missingInCLI) == 0 {
		fmt.Println("Basic CLI/API sync check: OK")
		return 0
	}

	fmt.Println("CLI/API sync issues detected:")
	if len(missingInAPI) > 0 {
		fmt.Println("\nCLI doc commands with no matching API method (possible doc-only CLI):")
		for _, s := range missingInAPI {
			fmt.Println("  -", s)
		}
	}
	if len(missingInCLI) > 0 {
		fmt.Println("\nExported API methods with no matching CLI doc (possible API-only):")
		for _, s := range missingInCLI {
			fmt.Println("  -", s)
		}
	}

	fmt.Println("\nThis is a best-effort check. Some commands map to multiple API calls or use different names.")
	fmt.Println("If these warnings are expected, whitelist them or improve mapping rules in scripts/verify_cli_api")

	if len(missingInAPI) > 0 || len(missingInCLI) > 0 {
		return 1
	}
	return 0
}
