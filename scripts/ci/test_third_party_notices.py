import importlib.util
import io
from pathlib import Path
import tarfile
import tempfile
import unittest
from unittest import mock


def load(name):
    script = Path(__file__).resolve().parents[1] / 'release' / name
    spec = importlib.util.spec_from_file_location(script.stem.replace('-', '_'), script)
    assert spec and spec.loader
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


notices = load('third_party_notices.py')
archives = load('check-archives.py')


class ThirdPartyNoticesTest(unittest.TestCase):
    def setUp(self):
        work = tempfile.TemporaryDirectory()
        self.addCleanup(work.cleanup)
        self.root = Path(work.name)
        (self.root / 'linked/deep').mkdir(parents=True)
        (self.root / 'unused').mkdir()
        self.source = self.root / 'linked/deep/copied.go'
        self.source.write_text('package deep\n')

    def render(self):
        return notices.render({'example.com/m v1.2.3': (self.root, {self.source})})

    def test_includes_texts_of_the_module_and_of_linked_packages_only(self):
        (self.root / 'LICENSE').write_text('module terms\n')
        (self.root / 'PATENTS').write_text('patent grant\n')
        (self.root / 'license.go').write_text('package m\n')
        (self.root / 'linked/COPYING.other').write_text('copied code terms\n')
        (self.root / 'unused/LICENSE').write_text('unused terms\n')
        text = self.render()
        for expected in ('\nexample.com/m v1.2.3\n', 'module terms', 'patent grant',
                         '--- linked/COPYING.other ---', 'copied code terms'):
            self.assertIn(expected, text)
        self.assertNotIn('unused terms', text)
        self.assertNotIn('package m', text)

    def test_includes_terms_that_only_a_source_comment_holds(self):
        (self.root / 'LICENSE').write_text('module terms\n')
        for comment in ('// Copyright Other\n//\n// Redistribution and use in source and\n// binary forms are permitted.\n',
                        '/*\nCopyright Other\n\nRedistribution and use in source and\nbinary forms are permitted.\n*/\n'):
            self.source.write_text(comment + '\npackage deep\n\n// ordinary comment\n')
            text = self.render()
            self.assertIn('--- linked/deep/copied.go ---\n\nCopyright Other\n\nRedistribution and use in source and\n'
                          'binary forms are permitted.\n', text)
            self.assertNotIn('ordinary comment', text)

    def test_includes_an_author_that_the_license_does_not_name(self):
        (self.root / 'LICENSE').write_text('Copyright (c) 2020 Module Team\n')
        self.source.write_text('// Copyright 2024 Module Team. All rights reserved.\n\npackage deep\n\n'
                               '/*\n© 2023 Other Author\nISC License\n*/\n')
        text = self.render()
        self.assertIn('© 2023 Other Author\nISC License\n', text)
        self.assertNotIn('2024 Module Team', text)

    def test_refuses_a_module_without_a_license(self):
        (self.root / 'NOTICE').write_text('only a notice\n')
        with self.assertRaisesRegex(SystemExit, 'example.com/m v1.2.3 has no license file'):
            self.render()

    def test_archive_check_requires_each_module_in_a_binary(self):
        info = 'relais-worker: go1.27.4\n\tpath\trelais\n\tdep\texample.com/m\tv1.2.3\th1:sum=\n'
        with mock.patch.object(archives.subprocess, 'check_output', return_value=info):
            self.check_archive('example.com/m v1.2.3\n')
            with self.assertRaisesRegex(AssertionError, 'example.com/m v1.2.3'):
                self.check_archive('example.com/m v1.2.2\n')

    def check_archive(self, notice):
        data = io.BytesIO()
        with tarfile.open(fileobj=data, mode='w') as tar:
            for name, text in (('NOTICE', notice), ('relais-worker', 'binary')):
                member = tarfile.TarInfo('base/' + name)
                member.size = len(text)
                tar.addfile(member, io.BytesIO(text.encode()))
        data.seek(0)
        with tarfile.open(fileobj=data) as tar:
            archives.check_notices(tar, 'base', {'NOTICE', 'relais-worker'})


if __name__ == '__main__':
    unittest.main()
