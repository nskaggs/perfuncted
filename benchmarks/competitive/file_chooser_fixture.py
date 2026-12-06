"""Record the exact file accepted by an isolated GTK chooser."""

import json
from pathlib import Path
import sys

import gi

gi.require_version("Gtk", "3.0")
from gi.repository import Gdk, GLib, Gtk


title, result_path, ready_path = sys.argv[1:]
Gtk.Settings.get_default().set_property("gtk-enable-animations", False)
dialog = Gtk.FileChooserDialog(title=title, action=Gtk.FileChooserAction.OPEN)
dialog.add_button("Open", Gtk.ResponseType.ACCEPT)
dialog.set_default_response(Gtk.ResponseType.ACCEPT)

def ready():
    Gdk.Display.get_default().sync()
    Path(ready_path).touch()
    return False

GLib.timeout_add(150, ready)
if dialog.run() == Gtk.ResponseType.ACCEPT:
    result = Path(result_path)
    pending = result.with_suffix(".tmp")
    pending.write_text(json.dumps(dialog.get_filename()), encoding="utf-8")
    pending.replace(result)
dialog.destroy()
