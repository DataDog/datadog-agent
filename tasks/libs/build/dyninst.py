"""Read the shared dyninst target-application toolchain matrix."""

import json
from pathlib import Path

TOOLCHAINS_PATH = Path(__file__).resolve().parents[3] / 'pkg/dyninst/testprogs/toolchains.json'


def default_toolchains(path: Path = TOOLCHAINS_PATH) -> list[str]:
    entries = json.loads(path.read_text(encoding='utf-8'))
    versions = []
    seen = set()
    for entry in entries:
        version = entry['version']
        if not version.startswith('go1.') or version in seen:
            raise ValueError(f'Invalid or duplicate dyninst toolchain: {version}')
        seen.add(version)
        if entry['default']:
            versions.append(version)
    if not versions:
        raise ValueError('The dyninst default toolchain matrix must not be empty')
    return versions
