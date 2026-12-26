"""Exercise the checker against isolated instruction trees."""
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest


class Routes(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        tools = self.root / ".agents/tools"
        tools.mkdir(parents=True)
        self.tool = tools / "check-instructions.py"
        shutil.copyfile(Path(__file__).with_name(self.tool.name), self.tool)
        self.entry = self.root / "AGENTS.md"
        self.entry.write_text("[Read](.agents/README.md) ✓", encoding="utf-8")
        (tools.parent / "README.md").write_text("[Guide](../some%20guide.md#task)")
        (self.root / "some guide.md").write_text("# Task")

    def invoke(self, code, *args):
        result = subprocess.run([sys.executable, "-B", self.tool, *args],
                                capture_output=True, text=True)
        self.assertEqual(result.returncode, code, result.stdout + result.stderr)
        return result.stdout

    def test_byte_limit(self):
        size = self.entry.stat().st_size
        self.invoke(0, "--max-bytes", str(size))
        self.assertIn("excess bytes: 1", self.invoke(1, "--max-bytes", str(size - 1)))
        self.invoke(2, "--max-bytes", "0")

    def test_broken_link_and_missing_route(self):
        (self.root / ".agents/extra.md").write_text("[Lost](lost.md)")
        output = self.invoke(1)
        self.assertIn("extra.md:1", output)
        self.assertIn("Missing direct", output)

    def test_missing_entry(self):
        self.entry.unlink()
        self.assertIn("AGENTS.md", self.invoke(1))


if __name__ == "__main__":
    unittest.main()
