package perfuncted_test

import (
	"context"
	"errors"
	"fmt"
	"image"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/accessibility"
	"github.com/nskaggs/perfuncted/v2/window"
)

func ExampleOpen() {
	s, err := perfuncted.Open(perfuncted.Require(perfuncted.CapabilityWindows))
	if err != nil {
		return
	}
	defer s.Close()
	w, err := s.Windows().Find(window.Match{TitleContains: "Dolphin"})
	if err != nil {
		return
	}
	original, err := w.Info()
	if err != nil || original.Maximized || original.Fullscreen || original.Minimized {
		return
	}
	defer func() { _ = w.Move(original.X, original.Y) }()
	if err := w.Move(120, 80); err != nil {
		return
	}
	moved, err := w.Info()
	if err != nil || moved.X != 120 || moved.Y != 80 {
		return
	}
	// Output:
}

func ExampleCapabilityStatus_Supports() {
	session := perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil)
	defer session.Close()

	status := session.Capability(perfuncted.CapabilityScreen)
	fmt.Println(status.Available, status.Supports("capture"))
	// Output: false false
}

func ExampleCapabilityError() {
	session := perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil)
	defer session.Close()

	_, err := session.Screen().WithContext(context.Background()).Grab(imageRect())
	fmt.Println(errors.Is(err, perfuncted.ErrUnavailable))
	// Output: true
}

func ExampleSession_Wait_cancellation() {
	session := perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil)
	defer session.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := session.WithContext(ctx).Wait(perfuncted.Predicate("never", func(context.Context) (bool, error) {
		return false, nil
	}))
	fmt.Println(errors.Is(err, context.Canceled))
	// Output: true
}

func ExampleAccessibilityLocator_ClickAndWait() {
	verifiedBack := func(ctx context.Context, target *perfuncted.Window, navigated perfuncted.Condition) error {
		locator := target.Locator(accessibility.Selector{Role: "button", Name: "Back"})
		receipt, _, err := locator.WithContext(ctx).ClickAndWait(navigated)
		if err != nil {
			return err
		}
		if receipt.Dispatch != accessibility.DispatchAccepted || receipt.Outcome.Status != accessibility.ActionOutcomeVerified {
			return errors.New("back action lacks accepted dispatch or verified navigation")
		}
		return nil
	}
	_ = verifiedBack
	// Output:
}

// imageRect keeps the examples focused on the public session contract.
func imageRect() (r image.Rectangle) {
	return image.Rect(0, 0, 1, 1)
}

func ExampleWindow_Locator() {
	s, err := perfuncted.Open(perfuncted.Require(perfuncted.CapabilityWindows, perfuncted.CapabilityAccessibility))
	if err != nil {
		return
	}
	defer s.Close()
	w, err := s.Windows().Find(window.Match{TitleContains: "Dolphin"})
	if err != nil {
		return
	}
	_, _ = w.Locator(accessibility.Selector{Role: "button", Name: "Back"}).Click()
}
