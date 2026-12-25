"""Compile the modules an app is known to import, before it starts.

usage: python -I -S -c <this> SECONDS STORE MANAGED NEW_VENV [PREVIOUS_VENV ...]

Python compiles a module when it is first imported, and a new version starts
with none of its modules compiled. This gives NEW_VENV the compiled form of
every module that was compiled in the newest previous version, from STORE where
it has it.

The app can write its own version's directory, so only the names of compiled
modules are taken from a previous version, never their contents. STORE names an
entry after the hash of the source, and Python checks that hash again on import
(PEP 552), so an entry is valid for any version that has the same source.

An interpreter in MANAGED, where uv installs them, comes without compiled
modules, and the app cannot write there to add them. Its library is compiled
here once.

No process of this script runs longer than SECONDS.
"""
import errno
import marshal
import os
import py_compile
import signal
import sys
import time
from binascii import crc32
from importlib.util import MAGIC_NUMBER, source_hash

limit, store, managed, new, *previous = sys.argv[1:]
end = time.monotonic() + int(limit)
suffix = f".{sys.implementation.cache_tag}.pyc"
CHECKED_HASH = b"\3\0\0\0"
# Parts of the standard library that apps do not import.
UNUSED = {"ensurepip", "idlelib", "lib2to3", "site-packages", "test", "tkinter", "turtledemo"}


def compiled(venv):
    """Yield the path within venv of every compiled module, without .py."""
    for top, _, files in os.walk(venv):
        if os.path.basename(top) == "__pycache__":
            package = os.path.relpath(os.path.dirname(top), venv)
            for name in files:
                if name.endswith(suffix):
                    yield os.path.join(package, name[: -len(suffix)])


def uncompiled_library():
    """Yield the modules of a managed interpreter that are not compiled."""
    library = os.path.dirname(os.path.realpath(os.__file__))
    if not library.startswith(os.path.realpath(managed) + os.sep):
        return
    for top, dirs, files in os.walk(library):
        dirs[:] = [d for d in dirs if d not in UNUSED and d != "__pycache__"]
        for name in files:
            stem, ext = os.path.splitext(name)
            if ext == ".py" and not os.path.exists(os.path.join(top, "__pycache__", stem + suffix)):
                yield os.path.join(top, name)


def put(path, data):
    partial = f"{path}.{os.getpid()}"
    with open(partial, "wb") as f:
        f.write(data)
    os.replace(partial, path)


def install(module):
    source = os.path.join(new, module + ".py")
    package, name = os.path.split(module)
    target = os.path.join(new, package, "__pycache__", name + suffix)
    # Opening a named pipe, for one, would wait for a writer.
    if os.path.exists(target) or not os.path.isfile(source):
        return
    with open(source, "rb") as f:
        text = f.read()
    digest = source_hash(text)
    kept = os.path.join(store, digest.hex() + suffix)
    try:
        with open(kept, "rb") as f:
            checksum, code = f.read(4), f.read()
    except FileNotFoundError:
        checksum = code = b""
    # A damaged entry would make the import fail instead of being ignored.
    if not code or checksum != crc32(code).to_bytes(4, "little"):
        module_code = compile(text, source, "exec", dont_inherit=True)
        code = MAGIC_NUMBER + CHECKED_HASH + digest + marshal.dumps(module_code)
        put(kept, crc32(code).to_bytes(4, "little") + code)
    os.makedirs(os.path.dirname(target), exist_ok=True)
    put(target, code)


def work(modules, library):
    for module in modules:
        try:
            install(module)
        except OSError as err:
            print(err, file=sys.stderr)
            break
        except Exception:
            pass  # The app's own import reports a source that does not compile.
    for source in library:
        try:
            py_compile.compile(source, doraise=True)
        except OSError as err:
            # An interpreter directory of the operator's own can be read-only.
            if err.errno not in (errno.EACCES, errno.EPERM, errno.EROFS):
                print(err, file=sys.stderr)
            break
        except Exception:
            pass


modules = next(filter(None, (list(compiled(venv)) for venv in previous)), [])
library = list(uncompiled_library())
workers = min(8, len(os.sched_getaffinity(0)) if hasattr(os, "sched_getaffinity") else os.cpu_count() or 1)
children = []
for i in range(workers):
    child = os.fork()
    if child == 0:
        signal.alarm(max(1, int(end - time.monotonic())))
        try:
            work(modules[i::workers], library[i::workers])
        finally:
            sys.stderr.flush()
            os._exit(0)
    children.append(child)
for child in children:
    _, status = os.waitpid(child, 0)
    if os.WIFSIGNALED(status):
        print("a worker was stopped by signal", os.WTERMSIG(status), file=sys.stderr)
