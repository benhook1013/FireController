"""Contract checks and a bounded model, not a claim about hosted runner timing."""
from collections import Counter
from pathlib import Path
import re
import unittest

ROOT = Path(__file__).resolve().parents[2]
WORKFLOW = ROOT / '.github/workflows/ci.yml'
WORKFLOW_SUPERSESSION = """concurrency:
  group: firecontroller-ci-${{ github.event_name }}-${{ github.ref }}
  cancel-in-progress: true
"""


def structure(text):
    """Drop comments and block-scalar bodies (step scripts), leaving YAML keys.

    The checks below read keys as text, so a script line or a comment must not
    look like a key, and a commented-out key must not satisfy a check.
    """
    kept, scalar = [], None
    for line in text.split('\n'):
        indent = len(line) - len(line.lstrip(' '))
        if scalar is not None:
            if not line.strip() or indent > scalar:
                continue
            scalar = None
        if line.lstrip().startswith('#'):
            continue
        if re.search(r':[ \t]*[|>][-+0-9]*[ \t]*$', line):
            scalar = indent
        kept.append(line)
    return '\n'.join(kept)


def key(name, indent=r'\s*'):
    """A YAML key at the given indent; YAML allows spaces before its colon."""
    return re.compile(r'^' + indent + name + r'[ \t]*:', re.M)


def inventory(text):
    """Read the deliberately explicit workflow shape; reject unmapped jobs."""
    text = structure(text)
    header, body = text.split('\njobs:\n', 1)
    assert WORKFLOW_SUPERSESSION in header
    assert len(re.findall(r'^  group:', header, re.M)) == 1
    assert not re.search(r'^  queue:', header, re.M)
    assert len(re.findall(r'^concurrency:', header, re.M)) == 1
    assert re.search(r'^      - develop$', header, re.M)
    assert re.search(r'^      - main$', header, re.M)
    assert '  pull_request:\n' in header
    # Every job is a block mapping; a flow-style job ("extra: {...}") would
    # hide from the split below, so any other line at job level is refused.
    assert all(re.fullmatch(r'[\w-]+:', line) for line in re.findall(r'^  (\S.*)$', body, re.M)), 'jobs must be block mappings'
    blocks = re.split(r'^  ([\w-]+):\n', body, flags=re.M)
    jobs = dict(zip(blocks[1::2], blocks[2::2]))
    assert set(jobs) == {'changes', 'static', 'linux', 'qualification', 'native-smoke', 'validate'}
    # Keys are read as text, so a quoted key could hide from these checks.
    assert not re.search(r'''^\s*(- )?['"][^'"]+['"]\s*:''', text, re.M), 'workflow keys must be unquoted'
    # Jobs share no repository-wide lanes; GitHub's account limit admits them.
    assert 'firecontroller-ci-slot' not in text
    assert not key('queue').search(text)
    assert len(key('concurrency').findall(text)) == 1
    expected_names = {
        'changes': 'Select checks', 'static': 'Source and browser checks', 'linux': 'Go race (${{ matrix.shard }})',
        'qualification': 'Packaged qualification',
        'native-smoke': 'Native smoke (${{ matrix.os }})', 'validate': 'validate',
    }
    result = []
    for job, block in jobs.items():
        assert f'    name: {expected_names[job]}\n' in block
        mandatory = block.split('      - name: Collate race timings\n', 1)[0] if job == 'linux' else block
        assert 'continue-on-error:' not in mandatory
        if job == 'linux':
            timing = block.removeprefix(mandatory)
            assert re.findall(r'^      - name: (.+)$', timing, re.M) == ['Collate race timings', 'Upload race timings']
            assert timing.count('continue-on-error: true') == 2
            assert timing.count('if: ${{ success() }}') == 2
        assert not key('ref', r'\s+').search(block), 'Checkout must retain the event revision'
        assert not key('max-parallel', r'\s+').search(block)
        assert not key('concurrency').search(block), f'job {job} must not join a shared lane'
        assert len(key('runs-on', '    ').findall(block)) == 1
        if job in ('linux', 'native-smoke'):
            axis = 'shard' if job == 'linux' else 'os'
            # Extra matrix dimensions/rows would invalidate the expanded inventory.
            matrix = block.split('      matrix:\n', 1)[1].split('    steps:', 1)[0]
            if job == 'native-smoke':
                assert re.search(r'^    runs-on: \$\{\{ matrix\.os \}\}$', block, re.M), 'native smoke must run on its matrix OS'
                matrix = matrix.split('    env:', 1)[0]
            assert set(re.findall(r'^        ([\w-]+)[ \t]*:', matrix, re.M)) == {axis}
            values = re.search(r'^        '+axis+r': \[([^]]+)\]$', block, re.M)[1].split(', ')
            assert len(values) == len(set(values))
            for value in values:
                result.append((expected_names[job].replace('${{ matrix.'+axis+' }}', value), job))
        else:
            result.append((expected_names[job], job))
    assert len(result) == 18
    assert len({name for name, _ in result}) == 18
    assert Counter(family for _, family in result) == {
        'linux': 12, 'native-smoke': 2, 'static': 1, 'qualification': 1, 'validate': 1, 'changes': 1,
    }
    assert {name for name, family in result if family == 'linux'} == {f'Go race ({i})' for i in range(12)}
    assert {name for name, family in result if family == 'native-smoke'} == {
        'Native smoke (windows-latest)', 'Native smoke (macos-latest)'}
    return result


class WorkflowAdmission:
    """Model GitHub's captured workflow group and latest-arrival replacement."""
    def __init__(self):
        self.active = {}
        self.cancelled = []

    def submit(self, run, event, ref):
        group = f'firecontroller-ci-{event}-{ref}'.lower()
        if group in self.active:
            self.cancelled.append(self.active[group])
        self.active[group] = run


class SchedulingTests(unittest.TestCase):
    def setUp(self):
        self.text = WORKFLOW.read_text()
        self.jobs = inventory(self.text)

    def test_real_inventory_includes_every_required_context(self):
        self.assertEqual(len(self.jobs), 18)
        self.assertIn(('Select checks', 'changes'), self.jobs)
        self.assertIn(('validate', 'validate'), self.jobs)

    def test_guards_refuse_lanes_extra_jobs_and_revision_changes(self):
        mutations = [
            self.text.replace('    runs-on: ubuntu-latest\n', '    concurrency:\n      group: firecontroller-ci-slot-0\n      queue: max\n      cancel-in-progress: false\n    runs-on: ubuntu-latest\n', 1),
            self.text.replace(WORKFLOW_SUPERSESSION, WORKFLOW_SUPERSESSION.replace('github.ref', 'github.run_id'), 1),
            self.text.replace(WORKFLOW_SUPERSESSION, WORKFLOW_SUPERSESSION.replace('github.event_name', 'github.run_id'), 1),
            self.text.replace(WORKFLOW_SUPERSESSION, WORKFLOW_SUPERSESSION.replace('  cancel-in-progress: true', '  queue: max\n  cancel-in-progress: false'), 1),
            self.text.replace('      - name: Run fresh race tests\n',
                              '      - name: Run fresh race tests\n        continue-on-error: true\n', 1),
            self.text.replace('      fail-fast: false\n      matrix:', '      fail-fast: false\n      max-parallel: 6\n      matrix:', 1),
            self.text.replace('    steps:\n', '    steps:\n      - with:\n          ref: main\n', 1),
            self.text.replace('    name: validate', '    name: renamed'),
            self.text.replace('      - develop\n', ''),
            re.sub(r'(?m)^(        os: \[.*)windows-latest', r'\1ubuntu-latest', self.text, count=1),
            self.text.replace('    runs-on: ${{ matrix.os }}\n', '    runs-on: ubuntu-latest\n', 1),
            self.text + '\n  uncounted:\n    runs-on: ubuntu-latest\n',
            self.text.replace('        shard:', "        'exclude': [{shard: 0}]\n        shard:", 1),
            self.text.replace('    runs-on: ubuntu-latest\n', "    'concurrency': shared\n    runs-on: ubuntu-latest\n", 1),
            self.text.replace('        shard:', '        other: [one, two]\n        shard:', 1),
            self.text.replace('    runs-on: ubuntu-latest\n', '    concurrency : shared\n    runs-on: ubuntu-latest\n', 1),
            self.text.replace('    runs-on: ${{ matrix.os }}\n', '    # runs-on: ${{ matrix.os }}\n    runs-on: ubuntu-latest\n', 1),
            self.text.replace('        shard:', '        exclude :\n          - shard: 0\n        shard:', 1),
            self.text.replace('\n  validate:\n', "\n  extra: {runs-on: ubuntu-latest, steps: [{run: 'echo ok'}], concurrency: shared}\n  validate:\n", 1),
        ]
        for changed in mutations:
            self.assertNotEqual(changed, self.text, 'a mutation must change the workflow')
            with self.subTest(changed=changed[-100:]):
                with self.assertRaises(AssertionError):
                    inventory(changed)

    def test_script_and_comment_text_is_not_read_as_keys(self):
        script = re.search(r'(?m)^(        run: \|\n)(          \S.*\n)', self.text)
        self.assertIsNotNone(script, 'workflow needs a run block for this check')
        changed = self.text.replace(script[0], script[1] + "          'transport': 'rclone'\n          # concurrency: shared\n" + script[2], 1)
        self.assertNotEqual(changed, self.text)
        self.assertEqual(inventory(changed), self.jobs)

    def test_latest_arrival_supersedes_only_the_same_pr_or_push_ref(self):
        admission = WorkflowAdmission()
        requests = [
            ('pr-45-old', 'pull_request', 'refs/pull/45/merge'),
            ('pr-89', 'pull_request', 'refs/pull/89/merge'),
            ('develop-old', 'push', 'refs/heads/develop'),
            ('main-old', 'push', 'refs/heads/main'),
            ('pr-45-new', 'pull_request', 'refs/pull/45/merge'),
            ('develop-new', 'push', 'refs/heads/develop'),
            ('main-new', 'push', 'refs/heads/main'),
        ]
        for request in requests:
            admission.submit(*request)
        self.assertEqual(admission.cancelled, ['pr-45-old', 'develop-old', 'main-old'])
        self.assertEqual(set(admission.active.values()), {'pr-45-new', 'pr-89', 'develop-new', 'main-new'})

    def test_many_revisions_keep_one_run_per_pr(self):
        admission = WorkflowAdmission()
        for revision in range(120):
            admission.submit(revision, 'pull_request', 'refs/pull/45/merge')
        self.assertEqual(list(admission.active.values()), [119])
        self.assertEqual(admission.cancelled, list(range(119)))


if __name__ == '__main__':
    unittest.main()
