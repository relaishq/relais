"""affected_packages lists changed packages, packages whose tests read a changed file, and their importers."""
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

from affected_packages import affected

M = 'example.com/m'
SCRIPT = Path(__file__).resolve().parent / 'affected_packages.py'


class AffectedPackagesTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        self.packages = []

    def package(self, rel, imports=(), test_imports=(), tests=None, embeds=()):  # embeds: //go:embed patterns
        directory = self.root / rel
        directory.mkdir(parents=True, exist_ok=True)
        names = []
        for name, body in (tests or {}).items():
            (directory / name).write_text(body)
            names.append(name)
        self.packages.append({'Dir': str(directory), 'ImportPath': f'{M}/{rel}', 'Imports': list(imports),
                              'TestImports': list(test_imports), 'TestGoFiles': names, 'EmbedPatterns': list(embeds)})

    def test_importers_are_transitive_and_include_test_imports(self):
        self.package('pkg/store')
        self.package('pkg/control', imports=[f'{M}/pkg/store'])
        self.package('cmd/control', test_imports=[f'{M}/pkg/control'])
        self.package('pkg/unrelated')
        self.assertEqual(affected({'pkg/store/redis.go'}, self.packages, self.root),
                         [f'{M}/cmd/control', f'{M}/pkg/control', f'{M}/pkg/store'])

    def test_testdata_change_selects_its_owner_and_other_readers(self):
        self.package('pkg/harness')
        self.package('pkg/opus', tests={'reader_test.go': 'open("../harness/testdata/tts.packets")'})
        self.package('pkg/other', tests={'other_test.go': 'nothing'})
        self.assertEqual(affected({'pkg/harness/testdata/tts.packets'}, self.packages, self.root),
                         [f'{M}/pkg/harness', f'{M}/pkg/opus'])

    def test_doc_change_selects_packages_whose_tests_read_it(self):
        self.package('cmd/signal', tests={'policy_test.go': 'os.ReadFile("../../docs/api_reference.md")'})
        self.package('cmd/other', tests={'other_test.go': 'nothing'})
        self.assertEqual(affected({'docs/api_reference.md'}, self.packages, self.root), [f'{M}/cmd/signal'])

    def test_go_source_read_as_text_selects_its_reader(self):
        self.package('cmd/load')
        self.package('internal/compat', tests={'preflight_test.go': 'os.ReadFile("../../cmd/load/soak.go")'})
        self.assertEqual(affected({'cmd/load/soak.go'}, self.packages, self.root),
                         [f'{M}/cmd/load', f'{M}/internal/compat'])

    def test_process_tests_that_build_a_command_by_name_are_selected(self):
        self.package('cmd/relais-control')
        self.packages[-1]['Name'] = 'main'
        self.package('cmd/relais-demo', tests={'smoke_test.go':
            'for _, name := range []string{"relais-relay", "relais-control"} { build("./cmd/"+name) }'})
        self.package('pkg/control', tests={'p_test.go': 'build("../../cmd/relais-control")'})
        self.package('pkg/other', tests={'o_test.go': 'os.ReadFile("..")'})
        self.assertEqual(affected({'cmd/relais-control/main.go'}, self.packages, self.root),
                         [f'{M}/cmd/relais-control', f'{M}/cmd/relais-demo', f'{M}/pkg/control'])

    def test_tests_reading_a_folder_or_a_case_list_are_selected(self):
        self.package('internal/rehearsal', tests={'t_test.go': 'readAll("deploy/aws/boot")'})
        self.package('scripts/ci/mutation', tests={'m_test.go': 'json.Unmarshal(cases)'})
        (self.root / 'scripts/ci/mutation/cases.json').write_text('{"file": "cmd/gates/main.go"}')
        self.assertEqual(affected({'deploy/aws/boot/install.sh', 'cmd/gates/main.go'}, self.packages, self.root),
                         [f'{M}/internal/rehearsal', f'{M}/scripts/ci/mutation'])

    def test_module_file_change_selects_every_package(self):
        self.package('pkg/a')
        self.package('cmd/b')
        self.assertEqual(affected({'go.mod'}, self.packages, self.root), [f'{M}/cmd/b', f'{M}/pkg/a'])

    def test_import_declarations_are_not_file_reads(self):
        self.package('pkg/media')
        self.package('cmd/echo', tests={'relay_test.go': 'import (\n\t"example.com/m/pkg/media"\n)\n'})
        self.assertEqual(affected({'pkg/media/dtls_test.go'}, self.packages, self.root), [f'{M}/pkg/media'])

    def test_repository_scanners_follow_any_go_change(self):
        self.package('pkg/x')
        self.package('internal/releasecompat')
        self.packages[-1]['ImportPath'] = 'github.com/relaishq/relais/internal/releasecompat'
        self.assertEqual(affected({'pkg/x/a.go'}, self.packages, self.root),
                         [f'{M}/pkg/x', 'github.com/relaishq/relais/internal/releasecompat'])
        self.assertEqual(affected({'docs/a.md'}, self.packages, self.root), [])
        self.assertEqual(affected({'internal/api/testdata/contract-v22.json'}, self.packages, self.root),
                         ['github.com/relaishq/relais/internal/releasecompat'])

    def test_path_built_with_filepath_join_selects_its_reader(self):
        self.package('internal/rehearsal', tests={'flake_test.go':
            'filepath.Join("..", "..", "scripts", "ci", "fixtures", "refusal.json")'})
        self.assertEqual(affected({'scripts/ci/fixtures/refusal.json'}, self.packages, self.root),
                         [f'{M}/internal/rehearsal'])

    def test_embedded_file_change_or_deletion_selects_its_package(self):
        self.package('cmd/demo', embeds=['web'])
        self.package('cmd/other')
        # The file may be deleted, so only the pattern can match it.
        self.assertEqual(affected({'cmd/demo/web/demo.js'}, self.packages, self.root), [f'{M}/cmd/demo'])

    def test_embed_patterns_follow_go_embed_rules(self):
        self.package('cmd/a', embeds=['assets/theme-?'])
        self.package('cmd/b', embeds=['assets/*.svg'])
        self.package('cmd/c', embeds=['web'])
        self.package('cmd/d', embeds=['all:web'])
        self.package('cmd/e', embeds=['assets/[^x].svg'])
        pick = lambda path: affected({path}, self.packages, self.root)
        self.assertEqual(pick('cmd/a/assets/theme-a/logo.svg'), [f'{M}/cmd/a'])
        self.assertEqual(pick('cmd/b/assets/logo.svg'), [f'{M}/cmd/b'])
        self.assertEqual(pick('cmd/b/assets/dark/logo.svg'), [])
        self.assertEqual(pick('cmd/c/web/.draft'), [])
        self.assertEqual(pick('cmd/d/web/.draft'), [f'{M}/cmd/d'])
        self.assertEqual(pick('cmd/e/assets/y.svg'), [f'{M}/cmd/e'])
        self.assertEqual(pick('cmd/e/assets/x.svg'), [])

    def test_go_file_embedded_by_a_parent_selects_both_packages(self):
        self.package('internal/evidence', embeds=['judge-src/*.go'])
        self.package('internal/evidence/judge-src')
        self.assertEqual(affected({'internal/evidence/judge-src/numbers.go'}, self.packages, self.root),
                         [f'{M}/internal/evidence', f'{M}/internal/evidence/judge-src'])

    def test_unknown_base_fails_instead_of_printing_nothing(self):
        result = subprocess.run([sys.executable, str(SCRIPT), 'no-such-ref-for-affected-test'], capture_output=True,
                                text=True, cwd=SCRIPT.parent)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(result.stdout, '')


if __name__ == '__main__':
    unittest.main()
