"""Contract checks and a bounded model, not a claim about hosted runner timing."""
from collections import Counter
from pathlib import Path
import re
import unittest

ROOT = Path(__file__).resolve().parents[2]
WORKFLOW = ROOT / '.github/workflows/ci.yml'
DOCS_SKIPPED = ('native-smoke', 'qualification', 'container', 'publish')
STAND_IN = "needs.changes.outputs.develop_stand_in == 'true'"
WORKFLOW_SUPERSESSION = """concurrency:
  group: firecontroller-ci-${{ github.event_name }}-${{ github.ref }}
  cancel-in-progress: ${{ github.event_name != 'push' }}
"""


PUBLICATION_GROUP = """    concurrency:
      group: container-publication-${{ github.ref }}
      queue: max
      cancel-in-progress: false
"""


def inventory(text):
    """Read the deliberately explicit workflow shape; reject unmapped jobs."""
    header, body = text.split('\njobs:\n', 1)
    assert WORKFLOW_SUPERSESSION in header
    assert len(re.findall(r'^  group:', header, re.M)) == 1
    assert not re.search(r'^  queue:', header, re.M)
    assert len(re.findall(r'^concurrency:', header, re.M)) == 1
    assert re.search(r'^      - develop$', header, re.M)
    assert re.search(r'^      - main$', header, re.M)
    assert '  pull_request:\n' in header
    blocks = re.split(r'^  ([\w-]+):\n', body, flags=re.M)
    jobs = dict(zip(blocks[1::2], blocks[2::2]))
    assert set(jobs) == {'changes', 'static', 'linux', 'qualification', 'container', 'native-smoke', 'validate', 'publish'}
    # Jobs share no repository-wide lanes; only publishers of one ref serialize.
    assert 'firecontroller-ci-slot' not in text
    assert len(re.findall(r'^\s*queue:', text, re.M)) == 1
    assert len(re.findall(r'^\s*concurrency:', text, re.M)) == 2
    expected_names = {
        'changes': 'Select development checks', 'container': 'Container runtime',
        'publish': 'Publish tested container',
        'static': 'Source and browser checks', 'linux': 'Go race (${{ matrix.shard }})',
        'qualification': 'Packaged qualification',
        'native-smoke': 'Native smoke (${{ matrix.os }})', 'validate': 'validate',
    }
    result = []
    for job, block in jobs.items():
        assert f'    name: {expected_names[job]}\n' in block
        if job == 'changes':
            # This optional setup failure selects the full matrix.
            block = block.replace('        continue-on-error: true # Failure only disables scope selection.\n', '')
        assert 'continue-on-error:' not in block
        # A first run checks out the event revision; only a rerun of a pull
        # request run checks out the live merge (CHECKOUT_REF).
        refs = re.findall(r'^\s+ref:.*$', block, re.M)
        assert all(r.strip() == 'ref: ${{ env.CHECKOUT_REF }}' for r in refs), 'Checkout must retain the event revision'
        assert not re.search(r'^\s+max-parallel:', block, re.M)
        if job == 'publish':
            assert PUBLICATION_GROUP in block, 'publication must stay serialized per ref'
        else:
            assert 'concurrency:' not in block, f'job {job} must not join a shared lane'
        if job in ('linux', 'native-smoke'):
            axis = 'shard' if job == 'linux' else 'os'
            matrix = block.split('      matrix:\n', 1)[1].split('    steps:', 1)[0]
            if job == 'native-smoke':
                matrix = matrix.split('    env:', 1)[0]
            # Extra matrix dimensions/rows would invalidate the expanded inventory.
            assert set(re.findall(r'^        ([\w-]+):', matrix, re.M)) == {axis}
            if job == 'linux':
                values = re.search(r"^        shard: \$\{\{ fromJSON\(needs\.changes\.outputs\.race_shards \|\| '\[([\d,]+)\]'\) \}\}$",
                                   block, re.M)[1].split(',')
                assert 'RACE_SHARDS: ${{ strategy.job-total }}' in block
            else:
                values = re.search(r'^        os: \[([^]]+)\]$', block, re.M)[1].split(', ')
            assert len(values) == len(set(values))
            for value in values:
                result.append((expected_names[job].replace('${{ matrix.'+axis+' }}', value), job))
        else:
            result.append((expected_names[job], job))
    assert len(result) == 20
    assert len({name for name, _ in result}) == 20
    assert Counter(family for _, family in result) == {
        'linux': 12, 'changes': 1, 'container': 1, 'publish': 1, 'native-smoke': 2, 'static': 1, 'qualification': 1, 'validate': 1,
    }
    assert {name for name, family in result if family == 'linux'} == {f'Go race ({i})' for i in range(12)}
    return result


class Scheduler:
    """Every offered job starts at once: GitHub's account runner limit is
    outside this model, and FireController imposes no lane of its own."""
    def __init__(self):
        self.now = 0
        self.active = []
        self.intervals = []

    def offer(self, run, name, duration=1):
        self.active.append((run, name, self.now + duration))
        self.intervals.append((self.now, self.now + duration, run, name))

    def step(self):
        self.now = min(end for _, _, end in self.active)
        done = [(run, name) for run, name, end in self.active if end == self.now]
        self.active = [a for a in self.active if a[2] != self.now]
        return done


class DevelopmentRun:
    """Full/website/docs DAG, with the real selector and gate prerequisites.

    This is a success-only DAG, not hosted timing. Failure/cancellation gate
    behavior is exercised by the real shell tests.
    """
    def __init__(self, scheduler, jobs, run, website=False, publish=True, slow=None, stand_in=False, docs=False,
                 full_race_required=False, race_shards=12):
        self.scheduler, self.run = scheduler, run
        omitted = set(DOCS_SKIPPED if docs else ())
        if docs and not (website or full_race_required):
            omitted.add('linux')
        if website:
            omitted.add('native-smoke')
        self.jobs = [(name, family) for name, family in jobs if family not in omitted
                     and (family != 'linux' or int(name.removeprefix('Go race (').removesuffix(')')) < race_shards)]
        self.publish = publish and not docs
        self.docs, self.stand_in, self.slow = docs, stand_in, slow
        self.done = set()
        self.offered = set()
        self.advance()

    def advance(self):
        for name, family in self.jobs:
            if name in self.offered:
                continue
            if family != 'changes' and 'Select development checks' not in self.done:
                continue
            if self.stand_in and family not in ('changes', 'validate'):
                continue
            if family == 'validate':
                required = {n for n, f in self.jobs if f not in ('validate', 'publish')
                            and not (self.stand_in and f != 'changes')}
                if not required <= self.done:
                    continue
            elif family == 'publish':
                if not self.publish or 'validate' not in self.done:
                    continue
            self.offered.add(name)
            self.scheduler.offer(self.run, name, 100 if name == self.slow else 1)

    def complete(self, name):
        self.done.add(name)
        self.advance()


class WorkflowAdmission:
    """Model GitHub's workflow group: a PR's newest arrival cancels its running
    run; a push run runs to the end and only the newest pending push waits."""
    def __init__(self):
        self.active = {}
        self.pending = {}
        self.cancelled = []

    def submit(self, run, event, ref):
        group = f'firecontroller-ci-{event}-{ref}'.lower()
        if group not in self.active:
            self.active[group] = run
        elif event == 'push':
            if group in self.pending:
                self.cancelled.append(self.pending[group])
            self.pending[group] = run
        else:
            self.cancelled.append(self.active[group])
            self.active[group] = run

    def finish(self, run):
        for group, current in list(self.active.items()):
            if current == run:
                del self.active[group]
                if group in self.pending:
                    self.active[group] = self.pending.pop(group)


class DevelopmentSchedulingTests(unittest.TestCase):
    def setUp(self):
        self.text = WORKFLOW.read_text()
        self.jobs = inventory(self.text)

    def finish(self, scheduler, runs):
        by_id = {run.run: run for run in runs}
        while scheduler.active:
            for run, name in scheduler.step():
                by_id[run].complete(name)
        for run in runs:
            expected = 2 if run.stand_in else len(run.jobs)
            if not run.publish and not run.stand_in and not run.docs:
                expected -= 1
            self.assertEqual(len(run.done), expected)
            intervals = {name: (start, end) for start, end, r, name in scheduler.intervals if r == run.run}
            gate_start = intervals['validate'][0]
            for name, (start, end) in intervals.items():
                if name not in ('validate', 'Publish tested container'):
                    self.assertLessEqual(end, gate_start)
                if name != 'Select development checks':
                    self.assertGreaterEqual(start, intervals['Select development checks'][1])
            if run.publish:
                self.assertGreaterEqual(intervals['Publish tested container'][0], intervals['validate'][1])

    def test_exact_development_inventory_and_preserved_conditions(self):
        self.assertEqual(len(self.jobs), 20)
        self.assertIn(WORKFLOW_SUPERSESSION, self.text)
        self.assertEqual(self.text.count("if: needs.changes.outputs.website_only != 'true'"), 1)
        self.assertEqual(self.text.count('    needs: [changes]\n'), 5)
        self.assertIn('needs: [changes, static, linux, qualification, container, native-smoke]', self.text)
        self.assertIn("if: github.event_name == 'push' && (github.ref == 'refs/heads/develop' || github.ref == 'refs/heads/main')", self.text)
        self.assertIn('      packages: write', self.text)
        self.assertIn('      actions: read', self.text)
        self.assertIn("python3 tools/ci/development-checks.py --base", self.text)
        self.assertIn('          sha256sum --check firecontroller-image.tar.sha256', self.text)

    def test_develop_pr_reuses_the_push_run_without_a_skipped_gate(self):
        jobs = dict(re.findall(r'^  ([\w-]+):\n(.*?)(?=^  [\w-]+:\n|\Z)', self.text.split('\njobs:\n', 1)[1], re.M | re.S))
        selector = jobs['changes']
        # Only a same-repository develop head whose base is already in develop.
        for fragment in ('[ "$EVENT_NAME" = pull_request ] && [ "$HEAD_REF" = develop ] && [ "$BASE_REF" != main ] && [ "$HEAD_REPO" = "$GH_REPO" ]',
                         'HEAD_REPO: ${{ github.event.pull_request.head.repo.full_name }}',
                         'compare/$BASE_SHA...$HEAD_SHA" --jq .behind_by || echo unknown',
                         'if [ "$behind" = 0 ]; then\n              echo develop_stand_in=true',
                         'echo develop_stand_in=false'):
            self.assertIn(fragment, selector)
        self.assertIn("    needs: [changes]\n    if: needs.changes.outputs.develop_stand_in != 'true'\n", jobs['static'])
        for job in ('qualification', 'container'):
            self.assertIn("    needs: [changes]\n    if: needs.changes.outputs.docs_only != 'true' && needs.changes.outputs.develop_stand_in != 'true'\n", jobs[job])
        self.assertIn("    if: needs.changes.outputs.website_only != 'true' && needs.changes.outputs.docs_only != 'true' && needs.changes.outputs.develop_stand_in != 'true'\n", jobs['native-smoke'])
        self.assertIn("&& (needs.changes.outputs.docs_only != 'true' || github.base_ref == 'main' || github.ref == 'refs/heads/develop')", jobs['linux'])
        self.assertIn("    needs: [changes, validate]\n", jobs['publish'])
        self.assertIn("&& needs.changes.outputs.docs_only != 'true'\n", jobs['publish'])
        # The gate always runs and mirrors the push run's own validate result
        # for the exact head; it is never a skipped stand-in.
        gate = jobs['validate']
        self.assertIn('    if: ${{ always() }}\n', gate)
        self.assertIn("        if: ${{ github.base_ref != 'main' && " + STAND_IN + " }}\n", gate)
        self.assertIn("        if: ${{ github.base_ref == 'main' || needs.changes.outputs.develop_stand_in != 'true' }}\n", gate)
        self.assertIn('HEAD_SHA: ${{ github.event.pull_request.head.sha }}', gate)
        self.assertIn('event=push&branch=develop&head_sha=$HEAD_SHA', gate)
        self.assertIn('"completed success") echo', gate)

    def test_develop_stand_in_runs_only_the_selector_and_the_gate(self):
        s = Scheduler()
        run = DevelopmentRun(s, self.jobs, 'develop-pr', publish=False, stand_in=True)
        self.finish(s, [run])
        self.assertEqual(run.done, {'Select development checks', 'validate'})

    def test_inventory_refuses_lanes_uncounted_jobs_and_altered_locks(self):
        for changed in [self.text.replace('    runs-on: ubuntu-latest\n', '    concurrency:\n      group: firecontroller-ci-slot-0\n      queue: max\n      cancel-in-progress: false\n    runs-on: ubuntu-latest\n', 1),
                        self.text.replace('container-publication-${{ github.ref }}', 'container-publication'),
                        self.text.replace('queue: max', 'queue: single', 1),
                        self.text.replace('      cancel-in-progress: false', '      cancel-in-progress: true', 1),
                        self.text.replace('      fail-fast: false\n      matrix:', '      fail-fast: false\n      max-parallel: 6\n      matrix:', 1),
                        self.text.replace(WORKFLOW_SUPERSESSION, WORKFLOW_SUPERSESSION.replace('github.ref', 'github.run_id'), 1),
                        self.text.replace(WORKFLOW_SUPERSESSION, WORKFLOW_SUPERSESSION.replace('github.event_name', 'github.run_id'), 1),
                        self.text.replace(WORKFLOW_SUPERSESSION, WORKFLOW_SUPERSESSION.replace("  cancel-in-progress: ${{ github.event_name != 'push' }}", '  queue: max\n  cancel-in-progress: false'), 1),
                        self.text.replace(WORKFLOW_SUPERSESSION, WORKFLOW_SUPERSESSION.replace("${{ github.event_name != 'push' }}", 'true'), 1),
                        self.text + '\n  unnoticed:\n    runs-on: ubuntu-latest\n',
                        self.text.replace('    name: Publish tested container', '    name: changed'),
                        self.text.replace('        shard:', '        extra: [a, b]\n        shard:', 1)]:
            with self.assertRaises(AssertionError):
                inventory(changed)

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
        # Only the PR run is cancelled; the running push runs finish and the
        # newest push of each branch waits to run next.
        self.assertEqual(admission.cancelled, ['pr-45-old'])
        self.assertEqual(set(admission.active.values()), {'pr-45-new', 'pr-89', 'develop-old', 'main-old'})
        self.assertEqual(set(admission.pending.values()), {'develop-new', 'main-new'})

    def test_develop_pushes_faster_than_a_run_still_get_verdicts(self):
        # 12 Dec 2026: pushes every 10-15 min, runs of ~25 min; cancelling
        # left develop with no finished run for hours.
        admission, finished = WorkflowAdmission(), []
        for revision in range(12):
            admission.submit(revision, 'push', 'refs/heads/develop')
            if revision % 2 == 1:  # a run finishes every second push
                run = admission.active['firecontroller-ci-push-refs/heads/develop']
                admission.finish(run)
                finished.append(run)
        self.assertGreaterEqual(len(finished), 5)
        self.assertEqual(admission.cancelled, [2, 4, 6, 8, 10])
        self.assertEqual(admission.active['firecontroller-ci-push-refs/heads/develop'], 11)

    def test_many_revisions_keep_one_run_per_pr(self):
        admission = WorkflowAdmission()
        for revision in range(120):
            admission.submit(revision, 'pull_request', 'refs/pull/45/merge')
        self.assertEqual(list(admission.active.values()), [119])
        self.assertEqual(admission.cancelled, list(range(119)))

    def test_single_full_run_starts_every_check_after_the_selector(self):
        s = Scheduler()
        run = DevelopmentRun(s, self.jobs, 'develop')
        self.finish(s, [run])
        # Seventeen checks start together once the selector finishes.
        self.assertEqual(sum(1 for start, _, _, _ in s.intervals if start == 1), 17)

    def test_develop_website_only_dag_runs_full_race_and_skips_native(self):
        s = Scheduler()
        run = DevelopmentRun(s, self.jobs, 'develop-website', website=True)
        self.finish(s, [run])
        self.assertEqual(run.done, {'Select development checks', 'Source and browser checks',
                                   'Packaged qualification', 'Container runtime', 'validate',
                                   'Publish tested container'} | {f'Go race ({i})' for i in range(12)})

    def test_docs_only_dag_runs_selector_source_checks_and_gate(self):
        for publish in (True, False):
            s = Scheduler()
            run = DevelopmentRun(s, self.jobs, 'docs', publish=publish, docs=True)
            self.finish(s, [run])
            self.assertEqual(run.done, {'Select development checks', 'Source and browser checks', 'validate'})

    def test_pr_does_not_publish(self):
        s = Scheduler()
        run = DevelopmentRun(s, self.jobs, 'PR', publish=False, race_shards=2)
        self.finish(s, [run])
        self.assertNotIn('Publish tested container', run.done)
        self.assertEqual({name for name in run.done if name.startswith('Go race')}, {'Go race (0)', 'Go race (1)'})

    def test_concurrent_runs_never_wait_on_each_other(self):
        # A slow shard in one run delays only that run's gate.
        s = Scheduler()
        runs = [DevelopmentRun(s, self.jobs, 'PR-A', publish=False, slow='Go race (0)'),
                DevelopmentRun(s, self.jobs, 'develop-B'),
                DevelopmentRun(s, self.jobs, 'develop-website', website=True)]
        self.finish(s, runs)
        gate = {r: start for start, _, r, name in s.intervals if name == 'validate'}
        self.assertEqual(gate['develop-B'], 2)
        self.assertEqual(gate['PR-A'], 101)


if __name__ == '__main__':
    unittest.main()
