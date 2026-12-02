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

// ExampleOpen moves a Dolphin window on a desktop that supports window positioning.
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
	s, err := perfuncted.Open(perfuncted.Require(perfuncted.CapabilityWindows, perfuncted.CapabilityAccessibility))
	if err != nil {
		return
	}
	defer s.Close()
	dialog, err := s.Windows().Find(window.Title("Open File"))
	if err != nil {
		return
	}
	cancel := dialog.Locator(accessibility.Selector{Role: "button", Name: "Cancel"})
	receipt, _, err := cancel.ClickAndWait(perfuncted.WindowClosed(dialog))
	if err != nil {
		fmt.Println(receipt.Dispatch, err)
		return
	}
	fmt.Println(receipt.Outcome.Status)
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
