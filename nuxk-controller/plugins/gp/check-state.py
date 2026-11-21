"""Select the GP state before installation or check a rollback target."""

from contextlib import closing
from filecmp import cmp
import json
from pathlib import Path
import sqlite3
import sys


SCHEMAS = {
    "v0.5.0-alpha.4": {"12"},
    "8748e6c39248ddda5ee8ce7f32d3b5049f2432b8": {"12"},
    "v0.5.0-alpha.5": {"12", "13"},
    "0f05cf164d6ab9bcb25b330ccb56ae9988732f2f": {"12", "13"},
}
DATABASE = Path("strategy-finder/state.sqlite3")


def present(path):
    return path.exists() or path.is_symlink()


def empty_initial_state(api2):
    if not present(api2):
        return True
    if not api2.is_dir() or api2.is_symlink():
        return False
    sqlite_dir = api2 / DATABASE.parent
    entries = list(api2.iterdir())
    return not entries or (
        entries == [sqlite_dir]
        and sqlite_dir.is_dir()
        and not sqlite_dir.is_symlink()
        and not any(sqlite_dir.iterdir())
    )


def copied_state_matches(original, copied, relative=Path(".")):
    # SQLite reconstructs shared memory from the WAL. Compare the WAL itself
    # and all other copied files, including settings and strategy assets.
    def entries(root):
        return {
            entry.name: entry for entry in (root / relative).iterdir()
            if not (relative == DATABASE.parent and entry.name == DATABASE.name + "-shm"
                    and entry.is_file() and not entry.is_symlink())
        }

    if original.is_symlink() or copied.is_symlink():
        return False
    left, right = entries(original), entries(copied)
    if left.keys() != right.keys():
        return False
    for name, before in left.items():
        after = right[name]
        if before.is_symlink() or after.is_symlink():
            return False
        if before.is_dir() and after.is_dir():
            if not copied_state_matches(original, copied, relative / name):
                return False
        elif not (before.is_file() and after.is_file() and not before.samefile(after)
                  and cmp(before, after, shallow=False)):
            return False
    return True


def schema(data, path):
    if not present(path):
        return None
    relative = path.relative_to(data)
    if not path.is_file():
        raise ValueError(f"{relative}: ожидался файл SQLite")
    try:
        with closing(sqlite3.connect(path.as_uri() + "?mode=ro", uri=True, timeout=1)) as db:
            row = db.execute("SELECT value FROM meta WHERE key = 'schema_version'").fetchone()
    except sqlite3.Error as error:
        raise ValueError(f"{relative}: не удалось прочитать схему SQLite ({error})") from error
    return str(row[0]) if row and row[0] is not None else "не указана"


def recorded_refs(plugin):
    try:
        state = json.loads((plugin / "state.json").read_text(encoding="utf-8"))
    except FileNotFoundError:
        return "", "", ""
    current = state.get("version", "")
    previous = state.get("previous", "")
    initializing = state.get("gp_initializing", "")
    if not all(isinstance(value, str) for value in (current, previous, initializing)):
        raise ValueError("state.json: неверный формат версии GP")
    return current, previous, initializing


def select_state(plugin, target, rollback):
    data = plugin / "data"
    api2 = data / "state-api2"
    api1 = data / "state"
    canonical = api2 / DATABASE
    legacy = api1 / DATABASE
    current, previous, initializing = recorded_refs(plugin)
    supported = SCHEMAS.get(target)

    if supported is None:
        if not present(api2):
            legacy_schema = schema(data, legacy)
            if legacy_schema is None or (legacy_schema.isdecimal() and int(legacy_schema) < 12):
                if current not in SCHEMAS or (rollback and target == previous and legacy_schema == "11"):
                    return "fresh"
        raise ValueError(f"версия {target} несовместима с данными API 2")

    canonical_schema = schema(data, canonical)
    if canonical_schema == "11" and current == target and initializing == "legacy":
        if schema(data, legacy) == "11" and copied_state_matches(api1, api2):
            return "legacy"
        raise ValueError(f"{canonical.relative_to(data)}: содержимое отличается от исходных данных схемы 11")
    if canonical_schema is not None and canonical_schema not in supported:
        raise ValueError(f"{canonical.relative_to(data)}: схема {canonical_schema} несовместима с версией {target}")
    if canonical_schema is not None and legacy.is_file() and canonical.samefile(legacy):
        return "reuse"

    legacy_schema = schema(data, legacy)
    if canonical_schema is not None:
        if legacy_schema in {"12", "13"}:
            raise ValueError(f"две независимые базы API 2: {canonical.relative_to(data)} и {legacy.relative_to(data)}")
        if legacy_schema not in {None, "11"}:
            raise ValueError(f"{legacy.relative_to(data)}: неподдерживаемая схема {legacy_schema}")
        return "reuse"

    canonical_exists = present(api2)
    if current == target:
        if initializing == "fresh" and not present(api1) and empty_initial_state(api2):
            return "fresh"
        if initializing == "legacy" and not canonical_exists and legacy_schema == "11":
            return "legacy"

    if current in SCHEMAS or canonical_exists or legacy_schema in {"12", "13"}:
        raise ValueError(f"отсутствует ожидаемая база {canonical.relative_to(data)}")
    if legacy_schema == "11":
        return "legacy"
    if legacy_schema is not None:
        raise ValueError(f"{legacy.relative_to(data)}: неподдерживаемая схема {legacy_schema}")
    if current or present(api1):
        raise ValueError(f"отсутствует база прежней установки {legacy.relative_to(data)}")
    return "fresh"


if __name__ == "__main__":
    if len(sys.argv) not in {3, 4} or (len(sys.argv) == 4 and sys.argv[3] != "rollback"):
        sys.exit("usage: check-state.py PLUGIN_ROOT TARGET_REF [rollback]")
    try:
        print(select_state(Path(sys.argv[1]).resolve(), sys.argv[2], len(sys.argv) == 4))
    except (AttributeError, OSError, ValueError, TypeError) as error:
        sys.exit(f"GP: проверка базы перед переключением: {error}")
