"""Package the two executables accepted by the Horizon AWG installer."""

import argparse
import gzip
import os
from pathlib import Path
import stat
import tarfile
from tempfile import NamedTemporaryFile


ELF_TARGET = {
    # ELF class, byte order, machine.
    "x86_64": (2, 1, 62),
    "aarch64": (2, 1, 183),
    "mips": (1, 2, 8),
    "mipsel": (1, 1, 8),
}


def check_binary(path, architecture):
    if not stat.S_ISREG(path.lstat().st_mode):
        raise ValueError(f"{path}: expected a regular ELF file")
    with path.open("rb") as binary:
        header = binary.read(20)
    elf_class, data_encoding, machine = ELF_TARGET[architecture]
    byte_order = "big" if data_encoding == 2 else "little"
    if (
        len(header) != 20
        or header[:7] != b"\x7fELF" + bytes((elf_class, data_encoding, 1))
        or int.from_bytes(header[16:18], byte_order) not in (2, 3)
        or int.from_bytes(header[18:20], byte_order) != machine
    ):
        raise ValueError(f"{path}: expected an ELF executable for {architecture}")


def package(architecture, daemon, awg, output):
    binaries = (("amneziawg-go", daemon), ("awg", awg))
    for _, path in binaries:
        check_binary(path, architecture)
    destination = output / f"nuxk-awg-{architecture}.tar.gz"
    temporary = NamedTemporaryFile(dir=output, prefix=destination.name + ".", delete=False)
    temporary_path = Path(temporary.name)
    try:
        with temporary:
            with gzip.GzipFile(filename="", mode="wb", fileobj=temporary, mtime=0) as compressed:
                with tarfile.open(fileobj=compressed, mode="w", format=tarfile.USTAR_FORMAT) as bundle:
                    for name, path in binaries:
                        with path.open("rb") as binary:
                            member = tarfile.TarInfo(name)
                            member.mode = 0o755
                            member.size = os.fstat(binary.fileno()).st_size
                            bundle.addfile(member, binary)
        temporary_path.chmod(0o644)
        temporary_path.replace(destination)
    finally:
        temporary_path.unlink(missing_ok=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("architecture", choices=ELF_TARGET)
    parser.add_argument("daemon", type=Path)
    parser.add_argument("awg", type=Path)
    parser.add_argument("output", type=Path)
    args = parser.parse_args()
    try:
        package(args.architecture, args.daemon, args.awg, args.output)
    except (OSError, ValueError) as error:
        parser.exit(1, f"{error}\n")


if __name__ == "__main__":
    main()
