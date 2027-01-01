import Clutter from 'gi://Clutter';
import GLib from 'gi://GLib';
import {bridgeError} from './errors.js';

function now() {
    return Number(GLib.get_monotonic_time?.() ?? Date.now() * 1000);
}

function keyState(pressed) {
    return pressed ? Clutter.KeyState.PRESSED : Clutter.KeyState.RELEASED;
}

function buttonState(pressed) {
    return pressed ? Clutter.ButtonState.PRESSED : Clutter.ButtonState.RELEASED;
}

export class Input {
    constructor() {
        const seat = global.backend?.get_default_seat?.() ??
            global.stage?.get_context?.()?.get_backend?.()?.get_default_seat?.();
        if (!seat?.create_virtual_device)
            throw new Error('GNOME virtual input devices are unavailable');
        this._keyboard = seat.create_virtual_device(Clutter.InputDeviceType.KEYBOARD_DEVICE);
        this._pointer = seat.create_virtual_device(Clutter.InputDeviceType.POINTER_DEVICE);
        if (!this._keyboard || !this._pointer)
            throw new Error('GNOME virtual input devices are unavailable');
        this._keymap = seat.get_keymap?.();
        this._layoutSignals = [];
        this._heldKeys = new Set();
    }

    enableLayoutText() {
        if (!this._keymap?.get_current_display_name || !this._keymap?.get_caps_lock_state ||
                !this._keyboard.notify_key || !global.get_pointer)
            return;
        this._layoutEpoch = now();
        try {
            for (const signal of ['keymap-changed', 'keymap-layout-group-changed']) {
                this._layoutSignals.push(global.backend.connect(signal, () => {
                    this._layoutEpoch = Math.max(now(), this._layoutEpoch + 1);
                }));
            }
        } catch (error) {
            this.disableLayoutText();
            console.warn(`perfuncted: GNOME layout typing unavailable: ${error}`);
        }
    }

    disableLayoutText() {
        for (const signal of this._layoutSignals.splice(0))
            global.backend.disconnect(signal);
    }

    get supportsLayoutText() {
        return this._layoutSignals.length === 2;
    }

    key(keyval, pressed) {
        keyval = Number(keyval);
        if (pressed)
            this._heldKeys.add(keyval);
        this._keyboard.notify_keyval(now(), keyval, keyState(pressed));
        if (!pressed)
            this._heldKeys.delete(keyval);
    }

    keyboardLayout() {
        if (!this.supportsLayoutText)
            throw bridgeError('Unsupported', 'GNOME layout typing is unavailable');
        // The strokes are resolved without modifiers. A mouse button in
        // the pointer state does not affect them, but a keyboard modifier can.
        const [, , state] = global.get_pointer();
        if (this._heldKeys.size || !Number.isInteger(state) || (state & 0xff) ||
                this._keymap.get_caps_lock_state())
            throw bridgeError('Unsupported', 'Release keys and turn off keyboard locks before typing layout text');
        return [this._keymap.get_current_display_name() ?? '', this._layoutEpoch];
    }

    typeLayoutText(expectedName, expectedEpoch, strokes) {
        const [name, epoch] = this.keyboardLayout();
        if (!name || expectedName !== name || expectedEpoch !== epoch)
            throw bridgeError('Unsupported', 'GNOME keyboard layout changed before typing');
        for (const stroke of strokes) {
            if (stroke.length < 1 || stroke.length > 3 || new Set(stroke).size !== stroke.length ||
                    stroke.some(key => !Number.isInteger(key) || key < 1 || key > 0x2ff))
                throw bridgeError('Unsupported', 'Invalid physical key stroke');
        }
        for (const stroke of strokes) {
            let pressed = 0;
            try {
                for (const code of stroke) {
                    this._keyboard.notify_key(now(), code, keyState(true));
                    pressed++;
                }
            } finally {
                while (pressed > 0)
                    this._keyboard.notify_key(now(), stroke[--pressed], keyState(false));
            }
        }
    }

    text(text) {
        // notify_keyval() is appropriate for ordinary text whose keysyms are
        // present in the active layout. Keep this path as real key input so a
        // held modifier remains held (for example Ctrl+C).
        const keyvals = [];
        for (const character of text) {
            const codepoint = character.codePointAt(0);
            let keyval = codepoint;
            if (character === '\n' || character === '\r')
                keyval = 0xff0d;
            else if (character === '\t')
                keyval = 0xff09;
            else if (character === '\b')
                keyval = 0xff08;
            else if (codepoint < 0x20 || codepoint > 0x7e)
                throw new Error('GNOME direct text input only supports ASCII; use paste for Unicode');
            keyvals.push(keyval);
        }
        for (const keyval of keyvals) {
            this.key(keyval, true);
            this.key(keyval, false);
        }
    }

    pasteText(text, clipboard) {
        // Mutter has no compositor-level text-commit primitive. Clipboard
        // Explicit paste is kept separate from direct typing so
        // it cannot consume modifiers belonging to the caller's key syntax.
        if (!clipboard || typeof clipboard.setText !== 'function')
            throw new Error('GNOME clipboard is required for Unicode text input');
        clipboard.setText(text);
        this.paste();
    }

    paste() {
        const control = 0xffe3;
        const v = 0x76;
        this.key(control, true);
        try {
            this.key(v, true);
            this.key(v, false);
        } finally {
            this.key(control, false);
        }
    }

    pointerMove(x, y) {
        const [cx, cy] = this.pointerLocation();
        if (cx === 0 && cy === 0 && x > 0 && y > 0) {
            // A headless Mutter seat starts on both hot-corner barriers.
            // A large jump can trigger Overview and consume the click. Exit
            // within one pixel of the origin. Either axis can be clamped
            // on the first motion, so finish the same step on the other.
            this._pointer.notify_absolute_motion(now(), 1, 1);
            this._pointer.notify_absolute_motion(now(), 1, 1);
        }
        this._pointer.notify_absolute_motion(now(), Number(x), Number(y));
    }

    pointerButton(button, pressed) {
        this._pointer.notify_button(now(), Number(button), buttonState(pressed));
    }

    scroll(axis, amount) {
        const value = Number(amount);
        if (!Number.isSafeInteger(value) || value === 0)
            throw new Error('scroll amount must be a non-zero integer number of clicks');
        if (axis !== 'horizontal' && axis !== 'vertical')
            throw new Error(`unsupported scroll axis ${axis}`);
        if (typeof this._pointer.notify_discrete_scroll !== 'function')
            throw new Error('GNOME discrete scrolling is unavailable');
        const source = Clutter.ScrollSource?.WHEEL ?? 0;
        const direction = axis === 'horizontal' ?
            (value < 0 ? Clutter.ScrollDirection.LEFT : Clutter.ScrollDirection.RIGHT) :
            (value < 0 ? Clutter.ScrollDirection.UP : Clutter.ScrollDirection.DOWN);
        const count = Math.abs(value);
        for (let i = 0; i < count; i++)
            this._pointer.notify_discrete_scroll(now(), direction, source);
    }

    pointerLocation() {
        const pointer = global.get_pointer?.();
        if (Array.isArray(pointer) && pointer.length >= 2)
            return [Number(pointer[0]), Number(pointer[1])];
        const tracker = global.display?.get_cursor_tracker?.();
        if (tracker?.get_pointer) {
            const pos = tracker.get_pointer();
            if (Array.isArray(pos) && pos.length >= 2)
                return [Number(pos[0]), Number(pos[1])];
        }
        throw bridgeError('Unsupported', 'GNOME pointer location is unavailable');
    }

}
