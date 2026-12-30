import St from 'gi://St';

import {bridgeError} from './errors.js';

export class Clipboard {
    constructor() {
        this._clipboard = St.Clipboard.get_default();
        if (!this._clipboard)
            throw new Error('GNOME clipboard is unavailable');
    }

    getText(primary = false) {
        return new Promise((resolve, reject) => {
            try {
                const type = primary ? St.ClipboardType.PRIMARY : St.ClipboardType.CLIPBOARD;
                const formats = this._clipboard.get_mimetypes(type);
                this._clipboard.get_text(type, (_clipboard, value) => {
                    // St returns null for both unsupported content and failed
                    // transfers. Neither is an empty text selection.
                    if (value == null && formats?.length)
                        reject(bridgeError('ClipboardRead', 'Could not read selection as text'));
                    else
                        resolve(value ?? '');
                });
            } catch (error) {
                reject(error);
            }
        });
    }

    setText(text) {
        this._clipboard.set_text(St.ClipboardType.CLIPBOARD, text);
    }
}
