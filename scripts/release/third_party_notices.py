#!/usr/bin/env python3
"""Print the license texts of everything linked into the release binaries."""
import json
import os
from pathlib import Path
import re
import subprocess

TARGETS = [(system, arch) for system in ('linux', 'darwin') for arch in ('amd64', 'arm64')]
BINARIES = ['relay', 'worker', 'control', 'signal', 'demo', 'load']
LICENSE = re.compile(r'(licen[cs]e|copying|notice|patents)([.-].*)?', re.IGNORECASE)
# Copied code can keep its terms or its author in a source comment only.
TERMS = re.compile(r'redistributions? (in|and use in) |permission is hereby granted|permission to use, copy'
                   r'|may be used freely|licensed under the apache license|code is licensed under', re.IGNORECASE)
HOLDER = re.compile(r'^\W*(?:portions |revisions )?(?:spdx-filecopyrighttext:|copyright|©) (.+)', re.IGNORECASE | re.MULTILINE)
COMMENT = re.compile(r'/\*.*?\*/|(?:^[ \t]*//[^\n]*\n)+', re.DOTALL | re.MULTILINE)
GO = 'Go standard library and runtime'


def linked_sources():
    """Return {title: (license root, {linked source files})} for Go and each module."""
    sources = {}
    packages = ['./cmd/relais-' + name for name in BINARIES] + ['./scripts/release/compat']
    goroot = Path(subprocess.check_output(['go', 'env', 'GOROOT'], text=True).strip())
    for system, arch in TARGETS:
        env = os.environ | {'CGO_ENABLED': '0', 'GOOS': system, 'GOARCH': arch}
        listed = subprocess.check_output(
            ['go', 'list', '-tags', 'noasm', '-deps', '-json=Dir,Module,Standard,GoFiles,SFiles,HFiles', *packages],
            text=True, env=env)
        decoder, position = json.JSONDecoder(), 0
        while position < len(listed.rstrip()):
            package, position = decoder.raw_decode(listed, position)
            position += len(listed[position:]) - len(listed[position:].lstrip())
            module = package.get('Module', {})
            if package.get('Standard'):
                title, root = GO, goroot
            elif module.get('Main'):
                continue
            else:
                title, root = f"{module['Path']} {module['Version']}", Path(module['Dir'])
            names = [name for kind in ('GoFiles', 'SFiles', 'HFiles') for name in package.get(kind, [])]
            sources.setdefault(title, (root, set()))[1].update(Path(package['Dir']) / name for name in names)
    return sources


def license_files(root, files):
    """Find license files in the root and in each linked package's parents."""
    places = {root}
    for directory in {file.parent for file in files}:
        while directory != root:
            places.add(directory)
            directory = directory.parent
    return sorted(entry for place in places for entry in place.iterdir()
                  if entry.is_file() and entry.suffix != '.go' and LICENSE.fullmatch(entry.name))


def holders(text):
    """Return the names in a text's copyright lines, without years and marks."""
    lines = (re.sub(r'all rights reserved|copyright|\(c\)|[\W\d]+', ' ', name, flags=re.IGNORECASE)
             for name in HOLDER.findall(text))
    return {' '.join(line.lower().split()) for line in lines}


def source_terms(files, licenses):
    """Return {comment: first file with it} for terms and authors that the licenses lack."""
    found = {}
    known = holders(licenses)
    for file in sorted(files):
        for comment in COMMENT.findall(file.read_text(encoding='utf-8')):
            text = '\n'.join(re.sub(r'^\s*(/\*|\*/|//|\*(?= |$))? ?', '', line).rstrip()
                             for line in comment.removesuffix('*/').splitlines()).strip('\n')
            if TERMS.search(' '.join(text.split())) or holders(text) - known:
                found.setdefault(text, file)
    return found


def render(sources):
    parts = ['The Relais binaries contain the third-party software below. Each part is\n'
             'followed by its own license texts and notices.\n']
    for title, (root, files) in sorted(sources.items()):
        licenses = license_files(root, files)
        if not any(re.match('licen|copying', entry.name, re.IGNORECASE) for entry in licenses):
            raise SystemExit(f'{title} has no license file')
        texts = [(entry, entry.read_text(encoding='utf-8')) for entry in licenses]
        texts += [(file, text) for text, file in source_terms(files, '\n'.join(text for _, text in texts)).items()]
        part = '=' * 78 + f'\n{title}\n' + '=' * 78 + '\n'
        for file, text in texts:
            part += f'\n--- {file.relative_to(root)} ---\n\n' + text.strip('\n') + '\n'
        parts.append(part)
    return '\n'.join(parts)


if __name__ == '__main__':
    print(render(linked_sources()), end='')
