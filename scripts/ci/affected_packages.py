#!/usr/bin/env python3
"""Print the Go packages a change can break: changed packages and every package that imports them.

A package's own tests are not enough. Process tests in cmd/ exercise pkg/ code, and
inventory tests read docs that another change edits. This lists:

- each package that owns a changed Go or testdata file, and each package whose //go:embed
  patterns cover a changed path (including a deleted one),
- each package whose test files name a changed file (Go source included) (repository-relative, or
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
IMPORTS = re.compile(r'^import\s*(\([^)]*\)|"[^"]*")', re.MULTILINE)
MODULE_FILES = {'go.mod', 'go.sum'}
MODULE = 'github.com/relaishq/relais/'
# Tests that scan the whole module's Go source (store scripts, contract inventories) and so
# depend on every Go file; the reader search cannot see that through their helper calls.
# releasecompat also hashes the private API and relay-leg contract fixtures.
REPOSITORY_SCANNERS = {MODULE + 'internal/releasecompat', MODULE + 'scripts/release/compat',
                       MODULE + 'pkg/sessionstore'}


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
    # Changed code reaches its importers; a changed test input reaches only the tests reading it.
    seeds, tests = set(), set()
    for path in changed:
        owner = owner_of(path, by_dir)
        if owner:
            local = str(Path(path).relative_to(Path(owner['Dir']).relative_to(root)))
            if 'testdata' in Path(local).parts or path.endswith('_test.go'):
                tests.add(owner['ImportPath'])
            elif path.endswith('.go'):
                seeds.add(owner['ImportPath'])
        seeds.update(p['ImportPath'] for p in packages if embeds(p, root / path))
    if MODULE_FILES & set(changed):  # a dependency change can reach any package
        seeds.update(p['ImportPath'] for p in packages)
    if any(path.endswith('.go') or path.startswith('scripts/release/') or '/testdata/contract-' in path
           for path in changed):
        tests.update(p['ImportPath'] for p in packages if p['ImportPath'] in REPOSITORY_SCANNERS)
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
    # What a test can name for the change: each changed path and enclosing directory (tests that
    # read a whole folder), and for each affected command its directory and quoted binary name
    # (process tests build it with go build ./cmd/<name>).
    named = set()
    for path in changed:
        parts = Path(path).parts
        named.update(str(Path(*parts[:n])) for n in range(2, len(parts) + 1))
    for p in packages:
        if p['ImportPath'] in result and p.get('Name') == 'main':
            named.add(str(Path(p['Dir']).relative_to(root)))
            named.add(f'"{Path(p["Dir"]).name}"')
    for p in packages:
        names = p.get('TestGoFiles', []) + p.get('XTestGoFiles', [])
        if not names:
            continue
        references = set()
        for ref in named:
            references.add(ref)
            if not ref.startswith('"'):
                relative = os.path.relpath(root / ref, p['Dir'])
                if set(Path(relative).parts) - {'.', '..'}:  # "..", "." would match everything
                    references.add(relative)
        # Test inputs listed in data files beside the tests (for example cases.json).
        files = [Path(p['Dir']) / n for n in names] + sorted(Path(p['Dir']).glob('*.json'))
        for file in files:
            # Import declarations name packages, not files the test reads.
            source = IMPORTS.sub('', file.read_text(errors='replace'))
            # filepath.Join("..", "..", "docs", "x.md") names ../../docs/x.md.
            source += '\n' + JOINED_LITERALS.sub('/', source)
            if any(ref in source for ref in references):
                tests.add(p['ImportPath'])
                break
    return sorted(result | tests)


def main():
    base = sys.argv[1] if len(sys.argv) > 1 else 'origin/main'
    root = Path(subprocess.run(['git', 'rev-parse', '--show-toplevel'], check=True, capture_output=True,
                               text=True).stdout.strip())
    print('\n'.join(affected(git_changes(base), go_packages(), root)))


if __name__ == '__main__':
    main()
