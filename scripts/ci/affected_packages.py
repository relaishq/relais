#!/usr/bin/env python3
"""Print the Go packages a change can break: changed packages and every package that imports them.

A package's own tests are not enough. Process tests in cmd/ exercise pkg/ code, and
inventory tests read docs that another change edits. This lists:

- each package that owns a changed Go or testdata file, and each package whose //go:embed
  patterns cover a changed path (including a deleted one),
- each package whose test files name a changed non-Go file (repository-relative, or
  relative to the test package's directory, such as ../../docs/api_reference.md),
- every package that imports any of those, directly or transitively, including through tests.

Usage: affected_packages.py [BASE]   (default origin/main; compares BASE...HEAD plus the working tree)
A failure (for example an unknown BASE) exits non-zero; an empty result prints nothing.
"""
import fnmatch
import json
import os
import re
import subprocess
import sys
from pathlib import Path

JOINED_LITERALS = re.compile(r'"\s*,\s*"')


def git_changes(base):
    def paths(*args):
        out = subprocess.run(['git', *args, '-z'], check=True, capture_output=True, text=True).stdout
        return [p for p in out.split('\0') if p]
    # --no-renames keeps both the old and the new path of a rename.
    return set(paths('diff', '--no-renames', '--name-only', f'{base}...HEAD')) | set(
        paths('diff', '--no-renames', '--name-only', 'HEAD')) | set(paths('ls-files', '--others', '--exclude-standard'))


def go_packages():
    out = subprocess.run(['go', 'list', '-json', './...'], check=True, capture_output=True, text=True).stdout
    decoder, packages, at = json.JSONDecoder(), [], 0
    while at < len(out):
        while at < len(out) and out[at].isspace():
            at += 1
        if at == len(out):
            break
        value, at = decoder.raw_decode(out, at)
        packages.append(value)
    return packages


def owner_of(path, by_dir):
    parts = Path(path).parts
    for n in range(len(parts) - 1, -1, -1):
        candidate = str(Path(*parts[:n])) if n else '.'
        if candidate in by_dir:
            return by_dir[candidate]
    return None


def embeds(package, path):
    """Whether a //go:embed pattern of the package covers path, even a deleted one.

    Follows go:embed: glob components match one path component each; a pattern that names a
    directory covers the files below it, except names starting with . or _ unless the pattern
    has the all: prefix.
    """
    try:
        parts = Path(path).relative_to(package['Dir']).parts
    except ValueError:
        return False
    patterns = package.get('EmbedPatterns', []) + package.get('TestEmbedPatterns', []) + package.get(
        'XTestEmbedPatterns', [])
    for pattern in patterns:
        include_hidden = pattern.startswith('all:')
        # Go negates a class with [^...]; fnmatch spells it [!...].
        glob = pattern.removeprefix('all:').strip('/').replace('[^', '[!').split('/')
        if len(parts) < len(glob) or not all(fnmatch.fnmatchcase(p, g) for p, g in zip(parts, glob)):
            continue
        below = parts[len(glob):]
        if include_hidden or not any(name[0] in '._' for name in below):
            return True
    return False


def affected(changed, packages, root):
    """Return sorted import paths affected by changed repository-relative paths."""
    root = Path(root)
    by_dir = {str(Path(p['Dir']).relative_to(root)): p for p in packages}
    seeds, other = set(), []
    for path in changed:
        owner = owner_of(path, by_dir)
        if owner:
            local = str(Path(path).relative_to(Path(owner['Dir']).relative_to(root)))
            if path.endswith('.go') or 'testdata' in Path(local).parts:
                seeds.add(owner['ImportPath'])
        seeds.update(p['ImportPath'] for p in packages if embeds(p, root / path))
        if not path.endswith('.go'):
            other.append(path)
    for p in packages:
        names = p.get('TestGoFiles', []) + p.get('XTestGoFiles', [])
        if not names or not other:
            continue
        references = set()
        for path in other:
            references.add(path)
            references.add(os.path.relpath(root / path, p['Dir']))
        for name in names:
            source = (Path(p['Dir']) / name).read_text(errors='replace')
            # filepath.Join("..", "..", "docs", "x.md") names ../../docs/x.md.
            source += '\n' + JOINED_LITERALS.sub('/', source)
            if any(ref in source for ref in references):
                seeds.add(p['ImportPath'])
                break
    importers = {}
    for p in packages:
        for dep in set(p.get('Imports', []) + p.get('TestImports', []) + p.get('XTestImports', [])):
            importers.setdefault(dep, set()).add(p['ImportPath'])
    result, queue = set(seeds), list(seeds)
    while queue:
        for importer in importers.get(queue.pop(), ()):
            if importer not in result:
                result.add(importer)
                queue.append(importer)
    return sorted(result)


def main():
    base = sys.argv[1] if len(sys.argv) > 1 else 'origin/main'
    root = Path(subprocess.run(['git', 'rev-parse', '--show-toplevel'], check=True, capture_output=True,
                               text=True).stdout.strip())
    print('\n'.join(affected(git_changes(base), go_packages(), root)))


if __name__ == '__main__':
    main()
