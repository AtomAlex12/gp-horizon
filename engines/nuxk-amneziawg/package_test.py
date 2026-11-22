"""Check the release archive contract shared with the Lite installer."""

from pathlib import Path
import subprocess
import sys
import tarfile
import tempfile
import unittest


PACK = Path(__file__).with_name("package-awg.py")
TARGETS = {
    "x86_64": (2, 1, 62),
    "aarch64": (2, 1, 183),
    "mips": (1, 2, 8),
    "mipsel": (1, 1, 8),
}


def fake_elf(target, payload):
    elf_class, data_encoding, machine = TARGETS[target]
    byte_order = "big" if data_encoding == 2 else "little"
    return (
        b"\x7fELF" + bytes((elf_class, data_encoding, 1)) + bytes(9)
        + (2).to_bytes(2, byte_order) + machine.to_bytes(2, byte_order) + payload
    )


class PackageTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.daemon = self.root / "daemon"
        self.awg = self.root / "command"
        self.output = self.root / "release"
        self.output.mkdir()

    def run_pack(self, target, check=True):
        result = subprocess.run([
            sys.executable, str(PACK), target, str(self.daemon), str(self.awg), str(self.output)
        ], text=True, capture_output=True)
        if check:
            self.assertEqual(result.returncode, 0, result.stderr)
        return result

    def test_archive_contains_exactly_two_regular_root_executables(self):
        for target in TARGETS:
            with self.subTest(target=target):
                daemon = fake_elf(target, b"daemon")
                tool = fake_elf(target, b"tool")
                self.daemon.write_bytes(daemon)
                self.awg.write_bytes(tool)
                self.run_pack(target)
                package = self.output / f"nuxk-awg-{target}.tar.gz"
                first_build = package.read_bytes()
                with tarfile.open(package, "r:gz") as bundle:
                    self.assertEqual(bundle.getnames(), ["amneziawg-go", "awg"])
                    for member, content in zip(bundle.getmembers(), (daemon, tool)):
                        self.assertTrue(member.isfile())
                        self.assertEqual(member.mode, 0o755)
                        with bundle.extractfile(member) as binary:
                            self.assertEqual(binary.read(), content)
                self.run_pack(target)
                self.assertEqual(package.read_bytes(), first_build)

    def test_mips_endianness_mismatch_does_not_create_an_archive(self):
        self.daemon.write_bytes(fake_elf("mipsel", b"daemon"))
        self.awg.write_bytes(fake_elf("mips", b"tool"))
        result = self.run_pack("mips", check=False)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("ELF", result.stderr)
        self.assertEqual(list(self.output.iterdir()), [])


if __name__ == "__main__":
    unittest.main()
