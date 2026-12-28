#!/usr/bin/env python3
"""Generate the Windows icon from the shared app icon using macOS sips."""
import pathlib
import struct
import subprocess
import tempfile

packaging = pathlib.Path(__file__).resolve().parent
source = packaging.parents[1] / 'ios/App/Resources/Assets.xcassets/AppIcon.appiconset/Icon1024.png'
sizes = (16, 24, 32, 48, 64, 128, 256)
with tempfile.TemporaryDirectory(prefix='wayveil-icon-') as temporary:
    images = []
    for size in sizes:
        output = pathlib.Path(temporary) / f'{size}.png'
        subprocess.run(['sips', '-z', str(size), str(size), str(source), '--out', str(output)],
                       check=True, stdout=subprocess.DEVNULL)
        images.append(output.read_bytes())
    offset = 6 + 16 * len(images)
    entries = []
    for size, data in zip(sizes, images):
        entries.append(struct.pack('<BBBBHHII', size % 256, size % 256, 0, 0, 1, 32, len(data), offset))
        offset += len(data)
    (packaging / 'Wayveil.ico').write_bytes(struct.pack('<HHH', 0, 1, len(images)) + b''.join(entries + images))
