"""affected_packages lists changed packages, packages whose tests read a changed file, and their importers."""
import tempfile
import unittest
from pathlib import Path

from affected_packages import affected

M = 'example.com/m'


class AffectedPackagesTests(unittest.TestCase):
    def setUp(self):
        self.root = Path(tempfile.mkdtemp())
        self.packages = []

    def package(self, rel, imports=(), test_imports=(), tests=None):
        directory = self.root / rel
        directory.mkdir(parents=True, exist_ok=True)
        names = []
        for name, body in (tests or {}).items():
            (directory / name).write_text(body)
            names.append(name)
        self.packages.append({'Dir': str(directory), 'ImportPath': f'{M}/{rel}', 'Imports': list(imports),
                              'TestImports': list(test_imports), 'TestGoFiles': names})

    def test_importers_are_transitive_and_include_test_imports(self):
        self.package('pkg/store')
        self.package('pkg/control', imports=[f'{M}/pkg/store'])
        self.package('cmd/control', test_imports=[f'{M}/pkg/control'])
        self.package('pkg/unrelated')
        self.assertEqual(affected({'pkg/store/redis.go'}, self.packages, self.root),
                         [f'{M}/cmd/control', f'{M}/pkg/control', f'{M}/pkg/store'])

    def test_testdata_change_selects_its_package(self):
        self.package('internal/api')
        self.assertEqual(affected({'internal/api/testdata/contract.json'}, self.packages, self.root), [f'{M}/internal/api'])

    def test_doc_change_selects_packages_whose_tests_read_it(self):
        self.package('cmd/signal', tests={'policy_test.go': 'os.ReadFile("../../docs/api_reference.md")'})
        self.package('cmd/other', tests={'other_test.go': 'nothing'})
        self.assertEqual(affected({'docs/api_reference.md'}, self.packages, self.root), [f'{M}/cmd/signal'])

    def test_harness_package_is_left_to_its_own_targets(self):
        self.package('pkg/callharness')
        self.packages[-1]['ImportPath'] = 'github.com/relaishq/relais/pkg/callharness'
        self.assertEqual(affected({'pkg/callharness/call.go'}, self.packages, self.root), [])


if __name__ == '__main__':
    unittest.main()
