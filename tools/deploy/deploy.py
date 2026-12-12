#!/usr/bin/env python3
"""Deploy the pushed develop commit to the FireController host. One command, same steps every time.

    python3 tools/deploy/deploy.py            # deploy origin/develop
    python3 tools/deploy/deploy.py --dry-run  # build and check only

Build and verify the exact image and installation payload from origin/develop.
The host verifies the package before starting the guarded rollout.
"""
import argparse
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import re
import shlex
import shutil
import subprocess
import sys
import tarfile
import tempfile

HERE = Path(__file__).resolve().parent
REPO = HERE.parent.parent
HOST = None  # required: "host" in the settings file or --host
REMOTE_ROOT = "/root/firecontroller-deploy"
DATA_ROOT = "/var/lib/firecontroller"
# Settings file (see docs/hosting.md). host, url and instance_file are
# required; other missing keys keep the defaults above. Host keys go to
# deploy_host.py --settings.
SETTINGS_FILE = Path(os.environ.get("FIRECONTROLLER_DEPLOY_SETTINGS", str(Path.home() / ".config/firecontroller/deploy.json")))
LOCAL_SETTINGS = ("host", "go", "wake_unit", "clients", "plugin")
REQUIRED_HOST_SETTINGS = ("url", "instance_file")
HOST_ONLY_SETTINGS = ("data_root", "deploy_root", "instance_file", "url", "kubectl", "namespace", "deployment", "keep_snapshots")


def load_settings(path):
    """Read the optional settings file; an absent file means the reference setup."""
    if not path.is_file():
        return {}
    values = json.loads(path.read_text())
    if not isinstance(values, dict):
        raise SystemExit("deploy settings must be a JSON object: " + str(path))
    unknown = set(values) - set(LOCAL_SETTINGS) - set(HOST_ONLY_SETTINGS)
    if unknown:
        raise SystemExit("unknown deploy settings in %s: %s" % (path, ", ".join(sorted(unknown))))
    return values
INSTALL = REPO / "tools" / "install"
CONTEXT = (
    "Dockerfile", ".dockerignore", "go.mod", "go.sum", "LICENSE", "NOTICE", "cmd", "internal", "webapp",
    "skills/firecontroller-use/SKILL.md", "skills/firecontroller-use/mcp_guidance.go",
)
RECEIVER = (
    "generation_package.py",
    "deploy_helper_consumer.py",
    "deploy_helper_package.py",
    "platform_prerequisites.py",
    "lifecycle_package.py",
)


def run(args, **kw):
    return subprocess.run(args, check=True, text=True, **kw)


def out(args, **kw):
    return run(args, capture_output=True, **kw).stdout.strip()


def require_clean_develop():
    run(["git", "-C", str(REPO), "fetch", "-q", "origin", "develop"])
    if out(["git", "-C", str(REPO), "status", "--porcelain", "--untracked-files=no"]):
        raise SystemExit("refusing: tracked changes in the checkout")
    head = out(["git", "-C", str(REPO), "rev-parse", "HEAD"])
    if head != out(["git", "-C", str(REPO), "rev-parse", "origin/develop"]):
        raise SystemExit("refusing: HEAD is not origin/develop; push first")
    return head


def parse_digest(listing, name):
    """Return the manifest digest of `name` from `ctr images ls` output."""
    for line in listing.splitlines()[1:]:
        cols = line.split()
        if len(cols) >= 3 and cols[0] == name and re.fullmatch(r"sha256:[0-9a-f]{64}", cols[2]):
            return cols[2]
    raise SystemExit("imported image not found on host: " + name)


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--host", help="ssh target; overrides the settings file")
    p.add_argument("--settings", type=Path, default=SETTINGS_FILE, help="deploy settings JSON (default %(default)s)")
    p.add_argument("--dry-run", action="store_true", help="build and verify the image and package locally")
    p.add_argument("--drain-seconds", type=int, default=600)
    p.add_argument("--backup-lock-wait", type=int,
                   help="independent seconds to wait for a running backup on the host (default 1200)")
    p.add_argument("--recover-crashloop", action="store_true", help="replace a verified offline, crash-looping Controller")
    p.add_argument("--confirm-prior-outcome", action="store_true", help="an interrupted earlier rollout will not arrive; clear its pending helper hold while the prior image is live")
    p.add_argument("--memory-limit", default="1536Mi", help="controller container memory limit, applied with every rollout")
    p.add_argument("--backup-max-bytes", type=int, help="set the managed local backup byte budget on the live Controller; omit to preserve current value")
    p.add_argument("--retention-mode", choices=["dry-run", "enabled"], help="explicitly set database retention mode on the live Controller; omit to preserve current mode")
    p.add_argument("--remote-mcp-mode", choices=["enable", "disable"], help="explicit MCP opt-in; enable only after staging the exact proxy location; omit to preserve current args")
    p.add_argument("--instance-health-mode", choices=["enable", "disable"], help="set or remove the instance health file flags; stage the host files first; omit to preserve current args")
    p.add_argument("--merge-gate-mode", choices=["enable", "disable"], help="set or remove the GitHub merge gate config flag; stage merge-gate.json and merge-gate.pem first; omit to preserve current args")
    a = p.parse_args(argv)
    if a.backup_lock_wait is not None and not 0 <= a.backup_lock_wait <= 86400:
        p.error("--backup-lock-wait must be between 0 and 86400 seconds")
    settings = load_settings(a.settings)
    a.host = a.host or settings.get("host", HOST)
    missing = [k for k in ("host",) + REQUIRED_HOST_SETTINGS if not (a.host if k == "host" else settings.get(k))]
    if missing and not a.dry_run:
        raise SystemExit("deploy settings %s must set: %s (see docs/hosting.md)" % (a.settings, ", ".join(missing)))
    a.settings_values = settings
    a.remote_root = settings.get("deploy_root", REMOTE_ROOT)
    a.data_root = settings.get("data_root", DATA_ROOT)
    a.host_settings = {k: v for k, v in settings.items() if k in HOST_ONLY_SETTINGS}
    args = sys.argv[1:] if argv is None else argv
    pinned = os.environ.get(PINNED_ENV)
    if not pinned:
        # The one deploy queue: wait on the machine lock (holder printed, freed
        # by the kernel if its process dies), then deploy develop as it is now.
        head = require_clean_develop()
        with local_machine_lock().held("deploy.py " + " ".join(args)):
            return run_pinned(develop_after_wait(head), args)
    if out(["git", "-C", str(REPO), "rev-parse", "HEAD"]) != pinned:
        raise SystemExit("refusing: pinned deploy tree is not at " + pinned)
    # Inherited from the parent above; taken here only for a direct pinned run.
    with local_machine_lock().held("deploy.py " + " ".join(args)):
        return deploy(a, pinned)


PINNED_ENV = "FIRECONTROLLER_DEPLOY_PINNED"


def develop_after_wait(head):
    """Return the develop head to deploy once this deploy holds the queue.

    Other deploys may have pushed while this one waited. Deploying the older
    commit validated before the wait would roll their work back, so the newest
    develop is deployed instead, provided it still contains this one.
    """
    run(["git", "-C", str(REPO), "fetch", "-q", "origin", "develop"])
    tip = out(["git", "-C", str(REPO), "rev-parse", "origin/develop"])
    if tip == head:
        return head
    if subprocess.run(["git", "-C", str(REPO), "merge-base", "--is-ancestor", head, tip]).returncode != 0:
        raise SystemExit("refusing: origin/develop no longer contains " + head + "; it was rewritten while this deploy waited")
    print("develop moved to", tip, "while this deploy waited; deploying it (it contains", head + ")", flush=True)
    return tip


def run_pinned(source, args):
    """Run this deploy from a private detached worktree of the commit validated now.

    The caller's checkout is checked once, before the machine lock wait, and the
    source is pinned after the wait, so edits or commits made there while the
    deploy queues neither abort it nor leak into the build: every file the deploy reads, its own code included, comes from
    the pinned worktree, which is removed afterwards.
    """
    work = Path(tempfile.mkdtemp(prefix="fc-deploy-source-"))
    tree = work / "FireController"
    run(["git", "-C", str(REPO), "worktree", "add", "--quiet", "--detach", str(tree), source])
    try:
        print("deploying", source, "from a pinned worktree; later changes to this checkout do not affect it", flush=True)
        child = subprocess.Popen([sys.executable, str(tree / "tools" / "deploy" / "deploy.py"), *args],
                                 env={**os.environ, PINNED_ENV: source})
        while True:
            try:
                return child.wait()
            except KeyboardInterrupt:
                continue  # the child got the same signal; let it finish its own cleanup
    finally:
        subprocess.run(["git", "-C", str(REPO), "worktree", "remove", "--force", str(tree)], stdout=subprocess.DEVNULL)
        shutil.rmtree(work, ignore_errors=True)


def local_machine_lock():
    """Load the workstation lock from tools/ci at run time.

    deploy.py ships inside the generation package, whose modules may import only
    the standard library and each other, so the local-only lock is loaded by path.
    """
    spec = importlib.util.spec_from_file_location("fc_machine_lock", REPO / "tools" / "ci" / "machine_lock.py")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def deploy(a, source):
    tag = "localhost/firecontroller:" + source
    print("building", tag, flush=True)
    sys.path.insert(0, str(HERE))
    from browser_asset_binding import source_binding
    with tempfile.TemporaryDirectory(prefix="fc-deploy-") as tmp:
        tmp = Path(tmp)
        metadata = tmp / "image.json"
        context = tmp / "context.tar"
        config = tmp / "docker-config"
        config.mkdir()
        git = ["git", "--no-replace-objects", "-C", str(REPO)]
        run(git + ["archive", "--output", str(context), source, *CONTEXT])
        with context.open("rb") as stream:
            run(["docker", "buildx", "build", "-q", "--platform", "linux/amd64", "--load", "--provenance=false",
                 "--metadata-file", str(metadata), "-t", tag, "--label", "org.opencontainers.image.revision=" + source,
                 "--label", "org.opencontainers.image.source=https://github.com/FireController-FireDevOps/FireController", "-"],
                stdin=stream, stdout=subprocess.DEVNULL, env={**os.environ, "DOCKER_CONFIG": str(config)})
        digest = json.loads(metadata.read_text()).get("containerimage.digest", "")
        if not re.fullmatch(r"sha256:[0-9a-f]{64}", digest):
            raise SystemExit("build did not report an immutable image digest")
        image = "localhost/firecontroller@" + digest
        cid = out(["docker", "create", "--pull=never", "--network=none", image])
        try:
            run(["docker", "cp", cid + ":/fcd", str(tmp / "fcd")])
        finally:
            run(["docker", "rm", "--volumes", cid], stdout=subprocess.DEVNULL)
        fcd_sha = hashlib.sha256((tmp / "fcd").read_bytes()).hexdigest()
        # The browser is built inside the image build, not committed. Export the
        # same (cached) web-assets stage to bind the hashes the host will serve.
        web_assets = tmp / "web-assets"
        with context.open("rb") as stream:
            run(["docker", "buildx", "build", "-q", "--platform", "linux/amd64", "--target", "web-assets",
                 "--output", "type=local,dest=" + str(web_assets), "-"],
                stdin=stream, stdout=subprocess.DEVNULL, env={**os.environ, "DOCKER_CONFIG": str(config)})
        (tmp / "assets.json").write_text(json.dumps(source_binding(web_assets, source)))
        rclone_sha = out([sys.executable, "-I", str(INSTALL / "qualified_rclone.py"), str(tmp / "rclone")])
        package = tmp / "generation.tar"
        package_args = ["--source", source, "--image", image]
        receipt = json.loads(out([sys.executable, "-I", str(INSTALL / "generation_package.py"),
                                  "assemble", "--repository", str(REPO), *package_args, "--fcd-sha256", fcd_sha,
                                  "--rclone", str(tmp / "rclone"), "--rclone-sha256", rclone_sha,
                                  "--output", str(package)]))
        package_sha = receipt.get("package_sha256", "")
        if not re.fullmatch(r"[0-9a-f]{64}", package_sha):
            raise SystemExit("generation package did not report an immutable digest")
        print("generation package sha256", package_sha, flush=True)
        print("fcd sha256", fcd_sha, flush=True)
        if a.dry_run:
            run([sys.executable, "-I", str(INSTALL / "generation_package.py"), "materialize", *package_args,
                 "--package", str(package), "--package-sha256", package_sha, "--output", str(tmp / "payload")])
            print("dry run: built and verified image and generation package")
            return 0

        ssh = ["ssh", "-o", "BatchMode=yes", a.host]
        run(ssh + ["install -d -m 0700 " + shlex.quote(a.remote_root)])
        remote_prefix = a.remote_root + "/" + source + "."
        remote = out(ssh + ["mktemp -d " + shlex.quote(remote_prefix + "XXXXXXXX")])
        if not re.fullmatch(re.escape(remote_prefix) + r"[A-Za-z0-9]{8}", remote):
            raise SystemExit("host did not return the expected release staging directory")
        payload = remote + "/payload"
        for filename in RECEIVER:
            with (tmp / filename).open("wb") as stream:
                run(git + ["show", source + ":tools/install/" + filename], stdout=stream)
        (tmp / "settings.json").write_text(json.dumps(a.host_settings))
        run(["scp", "-q", "-o", "BatchMode=yes"] + [str(tmp / f) for f in RECEIVER]
            + [str(package), str(tmp / "assets.json"), str(tmp / "settings.json"), a.host + ":" + remote + "/"])
        materialize = ["python3", "-I", remote + "/generation_package.py", "materialize", *package_args,
                       "--package", remote + "/generation.tar", "--package-sha256", package_sha, "--output", payload]
        run(ssh + [shlex.join(materialize)])

        print("importing image on host", flush=True)
        save = subprocess.Popen(["docker", "save", tag], stdout=subprocess.PIPE)
        try:
            run(ssh + ["k3s ctr -n k8s.io images import -"], stdin=save.stdout, stdout=subprocess.DEVNULL)
        finally:
            save.stdout.close()
            save_code = save.wait()
        if save_code != 0:
            raise SystemExit("docker save failed")
        imported = parse_digest(out(ssh + ["k3s ctr -n k8s.io images ls name==" + shlex.quote(tag)]), tag)
        if imported != digest:
            raise SystemExit("host image digest differs from the verified generation package")
        # An imported OCI index gets no CRI repo digest from its tag alone; name
        # the digest reference explicitly so the deployment can select it.
        run(ssh + ["k3s ctr -n k8s.io images tag --force " + shlex.quote(tag) + " " + shlex.quote(image)], stdout=subprocess.DEVNULL)

        host_cmd = ["python3", "-I", payload + "/deploy_host.py", "--source", source, "--image", image,
                    "--fcd", payload + "/fcd", "--fcd-sha256", fcd_sha, "--assets", remote + "/assets.json",
                    "--drain-seconds", str(a.drain_seconds), "--memory-limit", a.memory_limit]
        if a.backup_lock_wait is not None:
            host_cmd.extend(["--backup-lock-wait", str(a.backup_lock_wait)])
        if a.host_settings:
            host_cmd.extend(["--settings", remote + "/settings.json"])
        if a.retention_mode is not None:
            host_cmd.extend(["--retention-mode", a.retention_mode])
        if a.backup_max_bytes is not None:
            host_cmd.extend(["--backup-max-bytes", str(a.backup_max_bytes)])
        if a.remote_mcp_mode is not None:
            host_cmd.extend(["--remote-mcp-mode", a.remote_mcp_mode])
        if a.instance_health_mode is not None:
            host_cmd.extend(["--instance-health-mode", a.instance_health_mode])
        if a.merge_gate_mode is not None:
            host_cmd.extend(["--merge-gate-mode", a.merge_gate_mode])
        if a.recover_crashloop:
            host_cmd.append("--recover-crashloop")
        if a.confirm_prior_outcome:
            host_cmd.append("--confirm-prior-outcome")
        code = subprocess.run(ssh + [shlex.join(host_cmd)]).returncode
        if code == 0:
            install_restore_proof(git, source, tmp, ssh, a.host, remote, a.data_root, settings_url(a))
            refresh_local_clients(source, a.settings_values)
            publish_plugin(source, a.settings_values)
            refresh_wake_helper(source, a.settings_values)
        return code


def find_go(settings=None):
    """settings "go", else Go on PATH, else the newest SDK under ~/sdk."""
    if settings and settings.get("go"):
        return settings["go"]
    found = shutil.which("go")
    if found:
        return found
    sdks = sorted(Path.home().glob("sdk/go*/go/bin/go"))
    return str(sdks[-1]) if sdks else None


def refresh_wake_helper(source, settings=None):
    """Rebuild and restart this machine's fc-wake helper from the deployed source.

    deploy.py runs on the machine that hosts the helper, so a verified deploy
    also brings the helper to the same revision. Nothing happens when the helper
    was never installed here. A failure is reported but does not undo the
    verified server deploy.
    """
    settings = settings or {}
    unit = Path(settings.get("wake_unit", str(Path.home() / ".config/systemd/user/fc-wake.service")))
    if not unit.is_file():
        return
    go = find_go(settings)
    if go is None:
        print("fc-wake NOT refreshed: no Go toolchain found; run tools/wake/install.sh", flush=True)
        return
    result = subprocess.run(["sh", str(REPO / "tools/wake/install.sh")], cwd=REPO,
                            env={**os.environ, "GO": go, "CGO_ENABLED": "0"},
                            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    if result.returncode != 0:
        print("fc-wake NOT refreshed (install.sh exit %d): %s" % (result.returncode, result.stderr.strip()[-500:]), flush=True)
        return
    for line in (result.stdout + result.stderr).splitlines():
        if line.startswith("fc-wake:"):
            print(line, flush=True)
    print("fc-wake refreshed at", source, flush=True)


RESTORE_PROOF = ("restore_proof.py", "firecontroller-restore-proof.service", "firecontroller-restore-proof.timer")
HEARTBEAT = ("heartbeat.py", "firecontroller-heartbeat.service", "firecontroller-heartbeat.timer")


HEARTBEAT_URL = "https://controller.example.net"  # placeholder in the heartbeat unit


def settings_url(a):
    return a.settings_values.get("url", HEARTBEAT_URL)


def install_restore_proof(git, source, tmp, ssh, host, remote, data_root=DATA_ROOT, url=HEARTBEAT_URL):
    """Install the weekly restore-proof and the heartbeat host units from the deployed source.

    The heartbeat timer runs every five minutes but its service is skipped
    until the owner-private ping URL file exists on the host.
    """
    local = tmp / "restore-proof"
    local.mkdir()
    sources = [("tools/restore-proof/", f) for f in RESTORE_PROOF] + [("tools/heartbeat/", f) for f in HEARTBEAT]
    for directory, filename in sources:
        with (local / filename).open("wb") as stream:
            run(git + ["show", source + ":" + directory + filename], stdout=stream)
        if filename.endswith(".service"):
            # The unit names its paths and public origin literally; point them at this host.
            unit = local / filename
            unit.write_text(unit.read_text().replace(DATA_ROOT, data_root).replace(HEARTBEAT_URL, url))
    names = [f for _, f in sources]
    run(["scp", "-q", "-o", "BatchMode=yes"] + [str(local / f) for f in names] + [host + ":" + remote + "/"])
    staged = {f: shlex.quote(remote + "/" + f) for f in names}
    tools = shlex.quote(data_root + "/operator-health-tools")
    run(ssh + [" && ".join([
        "install -d -m 0700 " + shlex.quote(data_root + "/restore-proof-work") + " " + tools + " " + shlex.quote(data_root + "/operator-heartbeat"),
        "install -m 0700 " + staged[RESTORE_PROOF[0]] + " " + shlex.quote(data_root + "/operator-health-tools/restore_proof.py"),
        "install -m 0700 " + staged[HEARTBEAT[0]] + " " + shlex.quote(data_root + "/operator-health-tools/heartbeat.py"),
        "install -m 0644 " + " ".join(staged[f] for f in RESTORE_PROOF[1:] + HEARTBEAT[1:]) + " /etc/systemd/system/",
        "systemctl daemon-reload",
        "systemctl enable --now firecontroller-restore-proof.timer firecontroller-heartbeat.timer",
    ])])
    print("restore-proof and heartbeat units installed", flush=True)



RELEASE_DIR = re.compile(r"[0-9a-f]{40}")
PINNED_LAUNCHER = r"/[0-9a-f]{40}/bin/"


def refresh_local_clients(source, settings=None):
    """Bring this machine's fc, fcd, fcmcp, launchers and skills to the deployed source.

    Runs only where the clients are installed (<root>/current exists). The new
    release goes to <root>/<source> and `current` moves to it atomically;
    launchers that pinned an older release are moved to `current`; skills are
    installed for the configured scopes; old releases are pruned to `keep`.
    Open chats keep their running fcmcp and loaded skills until restarted.
    A failure is reported and leaves `current` where it was.
    """
    clients = dict((settings or {}).get("clients") or {})
    root = Path(clients.get("root", str(Path.home() / ".local/lib/firecontroller"))).expanduser()
    current = root / "current"
    if not current.is_symlink():
        return
    try:
        _refresh_local_clients(source, clients, root, current, find_go(settings))
    except (OSError, subprocess.CalledProcessError, ValueError, tarfile.TarError) as error:
        print("local clients NOT refreshed: %s" % error, flush=True)


def _refresh_local_clients(source, clients, root, current, go):
    if go is None:
        raise ValueError("no Go toolchain found")
    env = {**os.environ, "CGO_ENABLED": "0", "PATH": str(Path(go).parent) + os.pathsep + os.environ.get("PATH", "")}
    release = root / source
    with tempfile.TemporaryDirectory(prefix="fc-clients-") as work:
        work = Path(work)
        bins, out = work / "bin", work / "out"
        for name in ("fc", "fcd", "fcmcp"):
            subprocess.run([go, "build", "-trimpath", "-o", str(bins / name), "./cmd/" + name], cwd=REPO, env=env, check=True,
                           stdout=subprocess.DEVNULL)
        subprocess.run([sys.executable, str(REPO / "tools/release/package-clients.py"), str(bins), "linux-amd64", str(out), source],
                       cwd=REPO, env=env, check=True, stdout=subprocess.DEVNULL)
        archive = out / "firecontroller-linux-amd64.tar.gz"
        checksum = (out / (archive.name + ".sha256")).read_text().split()[0]
        if not release.exists():
            staging = Path(tempfile.mkdtemp(prefix="." + source + ".", dir=root))
            with tarfile.open(archive) as bundle:
                bundle.extractall(staging, filter="data")
            staging.chmod(0o700)
            os.replace(staging, release)
        link = root / (".current." + source)
        if link.is_symlink():
            link.unlink()
        link.symlink_to(release.name)
        os.replace(link, current)
        print("local clients at", source, flush=True)
        install_fctl(current, Path.home() / ".local/bin")
        repinned = repin_launchers(root, [Path(d).expanduser() for d in clients.get(
            "launcher_dirs", [str(Path.home() / ".local/bin"), str(Path.home() / ".config/firecontroller")])])
        if repinned:
            print("launchers moved to current:", ", ".join(repinned), flush=True)
        for scope in skill_scopes(clients, current):
            command = [sys.executable, str(REPO / "tools/release/package-clients.py"), "install-skills", "--archive", str(archive),
                       "--sha256", checksum, "--source", source, "--client", scope["client"],
                       "--scope-root", str(Path(scope["scope_root"]).expanduser()), "--apply"]
            if scope.get("managed"):
                command.extend(["--managed-current", str(current)])
            result = subprocess.run(command, cwd=REPO, env=env, capture_output=True, text=True)
            if result.returncode != 0:
                print("skills NOT installed for %s at %s: %s" % (scope["client"], scope["scope_root"], result.stderr.strip()[-300:]), flush=True)
            else:
                print("skills installed for %s at %s" % (scope["client"], scope["scope_root"]), flush=True)
    removed = prune_releases(root, current, int(clients.get("keep", 3)))
    if removed:
        print("pruned %d old client releases" % removed, flush=True)
    print("open chats keep their running fcmcp and loaded skills: restart the Codex app-server "
          "(codex app-server daemon restart) and start new Claude Code sessions to use", source[:8], flush=True)


def install_fctl(current, bin_dir):
    """Expose the installed CLI under a name that works in shells with an fc builtin."""
    bin_dir.mkdir(parents=True, exist_ok=True)
    launcher = bin_dir / "fctl"
    target = current.absolute() / "bin/fc"
    try:
        launcher.symlink_to(target)
    except FileExistsError:
        if not launcher.is_symlink() or launcher.readlink() != target:
            print("fctl NOT installed: existing path belongs to another installation:", launcher, flush=True)


def publish_plugin(source, settings=None):
    """Publish the skills plugin for the deployed source, then update this machine's installs.

    Opt-in with settings "plugin": {"branch": ..., "remote": ...}. The branch holds
    only the generated marketplace (docs/plugin.md), one
    commit per deployed revision, so plugin skills always match the live server.
    Claude Code and Codex installs of that marketplace on this machine are
    updated straight away; other machines pick it up through their own
    marketplace updates. A failure is reported and does not undo the deploy.
    """
    plugin = (settings or {}).get("plugin")
    if not plugin:
        return
    branch, remote = plugin.get("branch", "plugin"), plugin.get("remote", "origin")
    try:
        commit = _publish_plugin(source, branch, remote)
        print("plugin published: %s %s" % (branch, commit[:12]) if commit else "plugin unchanged on " + branch, flush=True)
    except (OSError, subprocess.CalledProcessError, ValueError) as error:
        print("plugin NOT published: %s" % error, flush=True)
        return
    refresh_local_plugins()
    if plugin.get("codex_account_plugin"):
        publish_account_plugin(source, plugin["codex_account_plugin"])


ACCOUNT_PLUGIN_STATE = Path.home() / ".local/state/firecontroller/account-plugin.json"
ACCOUNT_PLUGIN_PROMPT = """Use only the Plugin Creator tools, no shell. This updates the operator's own private plugin with the skills archive a FireController deploy built.
1) get_plugin_metadata for plugin_id {plugin_id}; note current_release_id.
2) update_plugin with plugin_id {plugin_id}, archive={archive}, expected_release_id=<that id>. Delete no paths.
3) get_plugin_files and check that skills/firecontroller-use/SKILL.md, skills/firecontroller-reviews/SKILL.md, skills/firecontroller-onboard/SKILL.md and .app.json are present.
End with one line of JSON: {{"ok": true|false, "release_id": "...", "version": "...", "diagnostics": "..."}}"""


def publish_account_plugin(source, plugin_id):
    """Add the deployed skills to the operator's Codex/ChatGPT account plugin.

    The account plugin already carries the MCP connector app; this overlays the
    release-matched skills so every Codex install signed in to the account gets
    them (docs/plugin.md). Plugin Creator has no direct API here, so one
    `codex exec` run makes the update; its update_plugin tool must be allowed
    without a prompt in the operator's Codex config. Skipped when the skills
    are unchanged since the last publish. A failure is reported only.
    """
    codex = shutil.which("codex")
    if not codex:
        print("account plugin NOT updated: codex not found", flush=True)
        return
    digest = subprocess.check_output(["git", "-C", str(REPO), "rev-parse", source + ":skills"], text=True).strip() + \
        subprocess.check_output(["git", "-C", str(REPO), "rev-parse", source + ":docs"], text=True).strip()
    state = json.loads(ACCOUNT_PLUGIN_STATE.read_text()) if ACCOUNT_PLUGIN_STATE.is_file() else {}
    if state.get(plugin_id) == digest:
        print("account plugin skills unchanged", flush=True)
        return
    manifests = []
    for marker in Path.home().glob(".codex/plugins/cache/*/*/.codex-remote-plugin-install.json"):
        try:
            if json.loads(marker.read_text()).get("remote_plugin_id") == plugin_id:
                manifests = sorted(marker.parent.glob("*/.codex-plugin/plugin.json"), key=lambda path: path.stat().st_mtime)
        except (OSError, ValueError):
            continue
    if not manifests:
        print("account plugin NOT updated: install it in Codex first (no cached manifest for %s)" % plugin_id, flush=True)
        return
    with tempfile.TemporaryDirectory(prefix="fc-account-plugin-") as work:
        archive = Path(work) / "skills-update.tar.gz"
        subprocess.run([sys.executable, str(REPO / "tools/release/package-clients.py"), "account-plugin-archive", "--source", source,
                        "--base-manifest", str(manifests[-1]), "--output", str(archive)], cwd=REPO, check=True, stdout=subprocess.DEVNULL)
        result = subprocess.run([codex, "exec", "--skip-git-repo-check", "-s", "read-only", "-C", work,
                                 ACCOUNT_PLUGIN_PROMPT.format(plugin_id=plugin_id, archive=archive)],
                                capture_output=True, text=True, timeout=900)
    lines = [line for line in result.stdout.splitlines() if line.startswith("{") and '"ok"' in line]
    outcome = {}
    try:
        outcome = json.loads(lines[-1]) if lines else {}
    except ValueError:
        pass
    if result.returncode != 0 or outcome.get("ok") is not True:
        print("account plugin NOT updated: %s" % (outcome.get("diagnostics") or (result.stderr or result.stdout).strip()[-300:]), flush=True)
        return
    state[plugin_id] = digest
    ACCOUNT_PLUGIN_STATE.parent.mkdir(parents=True, exist_ok=True)
    ACCOUNT_PLUGIN_STATE.write_text(json.dumps(state) + "\n")
    print("account plugin updated: %s %s" % (outcome.get("version"), outcome.get("release_id")), flush=True)


def _publish_plugin(source, branch, remote):
    git = ["git", "-C", str(REPO)]
    ref = "refs/remotes/%s/%s" % (remote, branch)
    fetched = subprocess.run(git + ["fetch", "-q", remote, "+refs/heads/%s:%s" % (branch, ref)], capture_output=True, text=True)
    parent = None
    if fetched.returncode == 0:
        parent = subprocess.check_output(git + ["rev-parse", ref], text=True).strip()
    elif "couldn't find remote ref" not in fetched.stderr:
        raise ValueError(fetched.stderr.strip()[-300:])
    with tempfile.TemporaryDirectory(prefix="fc-plugin-") as work:
        tree_dir, index = Path(work) / "tree", Path(work) / "index"
        subprocess.run([sys.executable, str(REPO / "tools/release/package-clients.py"), "build-plugin",
                        "--source", source, "--output", str(tree_dir)], cwd=REPO, check=True, stdout=subprocess.DEVNULL)
        git_dir = subprocess.check_output(git + ["rev-parse", "--absolute-git-dir"], text=True).strip()
        env = {**os.environ, "GIT_DIR": git_dir, "GIT_INDEX_FILE": str(index), "GIT_WORK_TREE": str(tree_dir)}
        subprocess.run(["git", "add", "-A", "."], env=env, check=True, cwd=tree_dir)
        tree = subprocess.check_output(["git", "write-tree"], env=env, cwd=tree_dir, text=True).strip()
    if parent and subprocess.check_output(git + ["rev-parse", parent + "^{tree}"], text=True).strip() == tree:
        return None
    command = git + ["commit-tree", tree, "-m", "Plugin for FireController %s" % source]
    if parent:
        command[4:4] = ["-p", parent]
    commit = subprocess.check_output(command, text=True).strip()
    subprocess.run(git + ["push", "-q", remote, "%s:refs/heads/%s" % (commit, branch)], check=True)
    return commit


def refresh_local_plugins():
    """Update this machine's Claude Code and Codex installs of the firecontroller marketplace."""
    claude = shutil.which("claude") or str(Path.home() / ".local/bin/claude")
    if Path(claude).is_file():
        listed = subprocess.run([claude, "plugin", "marketplace", "list"], capture_output=True, text=True)
        if listed.returncode == 0 and "firecontroller" in listed.stdout:
            for command in (["plugin", "marketplace", "update", "firecontroller"],
                            ["plugin", "update", "firecontroller@firecontroller"]):
                result = subprocess.run([claude] + command, capture_output=True, text=True)
                if result.returncode != 0:
                    print("Claude Code plugin NOT updated: " + (result.stderr or result.stdout).strip()[-300:], flush=True)
                    break
            else:
                print("Claude Code plugin updated (new sessions, or /reload-plugins, load it)", flush=True)
    codex = shutil.which("codex")
    if codex:
        listed = subprocess.run([codex, "plugin", "marketplace", "list"], capture_output=True, text=True)
        if listed.returncode == 0 and re.search(r"(?m)^firecontroller\s", listed.stdout):
            result = subprocess.run([codex, "plugin", "marketplace", "upgrade", "firecontroller"], capture_output=True, text=True)
            if result.returncode != 0:
                print("Codex plugin NOT updated: " + (result.stderr or result.stdout).strip()[-300:], flush=True)
            else:
                print("Codex plugin updated (restart the app-server daemon for open chats)", flush=True)


def skill_scopes(clients, current):
    """Configured skill scopes; by default the Claude Code links into `current`."""
    if "skills" in clients:
        return clients["skills"]
    if (Path.home() / ".claude/skills/firecontroller-use").is_symlink():
        return [{"client": "claude-code", "scope_root": str(Path.home()), "managed": True}]
    return []


def repin_launchers(root, directories):
    """Point launchers that name an old release folder at `current` instead."""
    pattern = re.compile(re.escape(str(root)) + PINNED_LAUNCHER)
    replacement = str(root / "current") + "/bin/"
    changed = []
    for directory in directories:
        if not directory.is_dir():
            continue
        for path in sorted(directory.rglob("*")):
            if not path.is_file() or path.is_symlink() or path.stat().st_size > 16384:
                continue
            if not (path.name.startswith(("fc-", "fcmcp-")) or path.name in ("launcher", "mcp-launcher")):
                continue
            try:
                text = path.read_text()
            except (OSError, UnicodeDecodeError):
                continue
            updated = pattern.sub(replacement, text)
            if updated != text:
                temporary = path.with_name("." + path.name + ".repin")
                temporary.write_text(updated)
                temporary.chmod(path.stat().st_mode & 0o7777)
                os.replace(temporary, path)
                changed.append(str(path))
    return changed


def prune_releases(root, current, keep):
    """Keep `current` plus the newest releases up to `keep`; remove the rest."""
    active = current.resolve().name
    referenced = set()
    for directory in (Path.home() / ".local/bin", Path.home() / ".config/firecontroller"):
        if directory.is_dir():
            for path in directory.rglob("*"):
                if path.is_file() and not path.is_symlink() and path.stat().st_size <= 16384:
                    try:
                        referenced.update(re.findall(re.escape(str(root)) + r"/([0-9a-f]{40})/", path.read_text()))
                    except (OSError, UnicodeDecodeError):
                        pass
    releases = sorted((p for p in root.iterdir() if p.is_dir() and not p.is_symlink() and RELEASE_DIR.fullmatch(p.name)),
                      key=lambda p: p.stat().st_mtime, reverse=True)
    kept = {active}
    pinned = referenced - kept  # still named by a launcher outside the repinned folders
    for release in releases:
        if len(kept) >= max(keep, 1):
            break
        kept.add(release.name)
    removed = 0
    for release in releases:
        if release.name not in kept and release.name not in pinned:
            shutil.rmtree(release)
            removed += 1
    return removed


if __name__ == "__main__":
    sys.exit(main())
