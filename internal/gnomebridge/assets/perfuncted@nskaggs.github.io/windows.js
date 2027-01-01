import Meta from 'gi://Meta';
import GLib from 'gi://GLib';

import {bridgeError} from './errors.js';

const WINDOW_INFO_SIGNATURE = '(ssssiiiiibbbb)';
const WINDOW_CHANGE_SIGNALS = [
    'notify::title',
    'notify::gtk-application-id',
    'notify::wm-class',
    'notify::minimized',
    'notify::maximized-horizontally',
    'notify::maximized-vertically',
    'notify::fullscreen',
    'position-changed',
    'size-changed',
];

function notFound(id) {
    const error = new Error(`window not found: ${id}`);
    error.name = 'io.github.nskaggs.perfuncted.Gnome1.Error.NotFound';
    return error;
}

function allWindows() {
    if (typeof global.display.list_all_windows === 'function')
        return global.display.list_all_windows();
    return global.get_window_actors().map(actor => actor.meta_window ?? actor.get_meta_window());
}

function visibleWindows() {
    return allWindows().filter(window => window &&
        typeof window.is_skip_taskbar === 'function' && !window.is_skip_taskbar());
}

function rectangle(window) {
    const rect = window.get_frame_rect();
    return [rect.x, rect.y, rect.width, rect.height];
}

function windowInfo(window) {
    const [x, y, width, height] = rectangle(window);
    const focused = global.display.get_focus_window?.() === window;
    const maximized = window.maximized_horizontally && window.maximized_vertically;
    const fullscreen = typeof window.is_fullscreen === 'function' ?
        window.is_fullscreen() : Boolean(window.fullscreen);
    const appId = typeof window.get_gtk_application_id === 'function' ?
        window.get_gtk_application_id() : '';
    return [
        String(window.get_stable_sequence()),
        window.get_title?.() ?? '',
        appId ?? '',
        window.get_wm_class?.() ?? '',
        Number(window.get_pid?.() ?? 0),
        x, y, width, height,
        focused,
        Boolean(window.minimized),
        Boolean(maximized),
        Boolean(fullscreen),
    ];
}

function findWindow(id) {
    return visibleWindows().find(window => String(window.get_stable_sequence()) === String(id));
}

export class Windows {
    constructor(emit) {
        this._emit = emit;
        this._signals = [];
        this._workspaceGeneration = GLib.uuid_string_random();
        this._workspaceSerial = 0;
        this._workspaceIDs = new Map();
    }

    enable() {
        const display = global.display;
        this._connect(display, 'window-created', (_display, window) => {
            if (!window?.is_skip_taskbar?.()) {
                this._watchWindow(window);
                this._emit('WindowAdded', WINDOW_INFO_SIGNATURE, windowInfo(window));
            }
        });
        this._connect(display, 'notify::focus-window', () => {
            const focused = display.get_focus_window?.() ?? null;
            this._emit('FocusChanged', 's', focused ? String(focused.get_stable_sequence()) : '');
            if (focused && visibleWindows().includes(focused))
                this._emit('WindowChanged', WINDOW_INFO_SIGNATURE, windowInfo(focused));
        });
        for (const window of visibleWindows())
            this._watchWindow(window);
    }

    disable() {
        for (const [object, signal] of this._signals.splice(0))
            object.disconnect(signal);
        this._workspaceIDs.clear();
    }

    _connect(object, signal, callback) {
        if (!object?.connect)
            return;
        try {
            this._signals.push([object, object.connect(signal, callback)]);
        } catch (error) {
            console.warn(`perfuncted: GNOME window signal ${signal} unavailable: ${error}`);
        }
    }

    _watchWindow(window) {
        this._connect(window, 'unmanaged', () => {
            this._emit('WindowRemoved', 's', String(window.get_stable_sequence()));
        });
        const changed = () => {
            if (visibleWindows().includes(window))
                this._emit('WindowChanged', WINDOW_INFO_SIGNATURE, windowInfo(window));
        };
        for (const signal of WINDOW_CHANGE_SIGNALS)
            this._connect(window, signal, changed);
    }

    list() {
        return visibleWindows().map(windowInfo);
    }

    _workspaces() {
        const manager = global.workspace_manager;
        const workspaces = new Map();
        // Keep the wrappers for live workspaces so IDs follow the native
        // objects even if their indices shift. Retired IDs are never reused.
        for (let index = 0; index < manager.n_workspaces; index++) {
            const workspace = manager.get_workspace_by_index(index);
            const id = this._workspaceIDs.get(workspace) ??
                `gnome:${this._workspaceGeneration}/${++this._workspaceSerial}`;
            workspaces.set(workspace, id);
        }
        this._workspaceIDs = workspaces;
        return workspaces;
    }

    listDesktops() {
        const active = global.workspace_manager.get_active_workspace();
        return Array.from(this._workspaces(), ([workspace, id], index) =>
            [id, Meta.prefs_get_workspace_name(index) ?? '', index + 1, workspace === active]);
    }

    _workspaceByID(id) {
        for (const [workspace, knownID] of this._workspaces()) {
            if (id === knownID)
                return workspace;
        }
        throw bridgeError('DesktopNotFound', `virtual desktop not found: ${id}`);
    }

    switchDesktop(id) {
        const workspace = this._workspaceByID(id);
        const manager = global.workspace_manager;
        if (workspace !== manager.get_active_workspace())
            workspace.activate(global.get_current_time());
        return workspace === manager.get_active_workspace();
    }

    setWindowDesktop(windowID, desktopID) {
        const workspace = this._workspaceByID(desktopID);
        this.act(windowID, window => {
            if (window.is_on_all_workspaces())
                throw bridgeError('DesktopAssignmentUnsupported', 'Window is visible on all workspaces');
            if (window.get_workspace() !== workspace)
                window.change_workspace(workspace);
        });
    }

    getWindowDesktop(windowID) {
        const window = findWindow(windowID);
        if (!window)
            throw notFound(windowID);
        const sticky = window.is_on_all_workspaces();
        const id = sticky ? '' : this._workspaces().get(window.get_workspace()) ?? '';
        return [windowInfo(window), id, sticky];
    }

    snapshots(id) {
        const windows = id ? [findWindow(id)] : visibleWindows();
        return windows.map(window => {
            if (!window)
                throw notFound(id);
            const client = window.get_client_content_rect?.();
            return [windowInfo(window), client?.x ?? 0, client?.y ?? 0,
                client?.width ?? 0, client?.height ?? 0];
        });
    }

    get(id) {
        const window = findWindow(id);
        if (!window)
            throw notFound(id);
        return windowInfo(window);
    }

    active() {
        const window = global.display.get_focus_window?.();
        return window && !window.is_skip_taskbar?.() ? windowInfo(window) :
            ['', '', '', '', 0, 0, 0, 0, 0, false, false, false, false];
    }

    act(id, callback) {
        const window = findWindow(id);
        if (!window)
            throw notFound(id);
        callback(window);
    }

    activate(id) { this.act(id, window => window.activate(global.get_current_time())); }
    move(id, x, y) { this.act(id, window => window.move_frame(true, x, y)); }
    resize(id, width, height) {
        this.act(id, window => {
            const rect = window.get_frame_rect();
            window.move_resize_frame(true, rect.x, rect.y, width, height);
        });
    }
    minimize(id) { this.act(id, window => window.minimize()); }
    maximize(id) { this.act(id, window => window.maximize(Meta.MaximizeFlags.BOTH)); }
    restore(id) {
        this.act(id, window => {
            window.unminimize();
            window.unmaximize(Meta.MaximizeFlags.BOTH);
        });
    }
    fullscreen(id) { this.act(id, window => window.make_fullscreen()); }
    unfullscreen(id) { this.act(id, window => window.unmake_fullscreen()); }
    close(id) { this.act(id, window => window.delete(global.get_current_time())); }
}

export {WINDOW_INFO_SIGNATURE};
