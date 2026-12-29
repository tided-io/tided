"""A TIDED store for the length of one test run, so that a run adds nothing to the store you keep."""
import contextlib, os, shutil, signal, tempfile, time


@contextlib.contextmanager
def own_store():
    """Point TIDED_HOME at a new store. At the end stop the daemon `tided sync` started on it, and
    remove it."""
    before = os.environ.get("TIDED_HOME")
    home = tempfile.mkdtemp(prefix="tided-run-")
    os.environ["TIDED_HOME"] = home
    try:
        yield home
    finally:
        if before is None:
            del os.environ["TIDED_HOME"]
        else:
            os.environ["TIDED_HOME"] = before
        stop_daemon(home)
        shutil.rmtree(home, ignore_errors=True)


def stop_daemon(home, wait=15):
    """Stop the daemon that keeps the store, if there is one, and wait until it has ended."""
    try:
        with open(os.path.join(home, "daemon.pid")) as f:
            pid = int(f.read())
        os.kill(pid, signal.SIGTERM)
    except (OSError, ValueError):
        return
    end = time.time() + wait
    while time.time() < end:
        try:
            os.kill(pid, 0)
        except OSError:
            return
        time.sleep(0.1)
