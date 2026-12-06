const focused = workspace.activeWindow;
const activeOnly = typeof pfActiveOnly !== 'undefined' && pfActiveOnly;
const focusID = focused ? String(focused.internalId) : null;
const inventory = workspace.windowList()
    .filter(w => w.normalWindow && (!activeOnly || String(w.internalId) === focusID)).map(w => {
    const frame = w.frameGeometry;
    return {
        NativeID: String(w.internalId),
        Title: String(w.caption || ''),
        AppID: String(w.resourceName || ''),
        Class: String(w.resourceClass || ''),
        PID: Number(w.pid) || 0,
        X: Math.trunc(frame.x),
        Y: Math.trunc(frame.y),
        W: Math.trunc(frame.width),
        H: Math.trunc(frame.height),
        Active: String(w.internalId) === focusID,
        Minimized: !!w.minimized,
        Maximized: Number(w.maximizeMode) === 3,
        Fullscreen: !!w.fullScreen,
        KeepAbove: !!w.keepAbove,
        KeepBelow: !!w.keepBelow,
        Shaded: !!w.shade,
        Shadeable: !!w.shadeable,
        OnAllDesktops: !!w.onAllDesktops,
        DesktopIDs: (w.desktops || []).map(d => String(d.id)).join(','),
        Tiled: !!w.tile
    };
});
output_result(JSON.stringify(activeOnly ? inventory[0] || null : inventory));
