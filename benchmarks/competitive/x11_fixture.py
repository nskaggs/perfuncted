"""Create disposable authority for an isolated benchmark server."""

import os
from pathlib import Path
import struct


def setup_authority(directory):
    """The display number is assigned by Xvfb after it loads this cookie."""
    path = Path(directory) / "Xauthority"
    with open(path, "xb", opener=private_file) as stream:
        stream.write(struct.pack(">H", 65535))  # FamilyWild, in this private file only.
        for field in (b"", b"", b"MIT-MAGIC-COOKIE-1", os.urandom(16)):
            stream.write(struct.pack(">H", len(field)))
            stream.write(field)
    return str(path)


def private_file(path, flags):
    return os.open(path, flags, 0o600)
