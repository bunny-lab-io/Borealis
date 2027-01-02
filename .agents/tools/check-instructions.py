"""Check Borealis instruction routing without loading a model or using the network."""
import argparse
from pathlib import Path
import re
from urllib.parse import unquote, urlsplit


def check(root, limit):
    entry = root / "AGENTS.md"
    modules = root / ".agents"
    files = sorted(p for p in modules.rglob("*.md")
                   if "skills" not in p.relative_to(modules).parts)
    errors = []
    routes = set()
    if not (modules / "README.md").is_file():
        errors.append("missing .agents/README.md")
    for path in [entry, *files]:
        name = path.relative_to(root)
        try:
            data = path.read_bytes()
            text = data.decode("utf-8")
        except (OSError, UnicodeError) as exc:
            errors.append(f"{name}: {exc}")
            continue
        if path == entry:
            print(f"AGENTS.md: {len(data)} bytes, budget {limit}")
            if len(data) > limit:
                errors.append(f"AGENTS.md exceeds budget (excess bytes: {len(data) - limit})")
        if not text.strip():
            errors.append(f"{name}: empty instruction file")
        for number, line in enumerate(text.splitlines(), 1):
            for link in re.findall(r"\]\(([^)]*)\)", line):
                url = urlsplit(link)
                if url.scheme or url.netloc or not url.path:
                    continue
                dest = (path.parent / unquote(url.path)).resolve()
                if not dest.is_relative_to(root) or not dest.is_file():
                    errors.append(f"{name}:{number}: broken local file link {link!r}")
                elif path == entry:
                    routes.add(dest)
    for path in files:
        if path not in routes:
            errors.append(f"Missing direct AGENTS.md route to {path.relative_to(root)}")
    return errors


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--max-bytes", type=int, default=32768)
    args = parser.parse_args()
    if args.max_bytes < 1:
        parser.error("--max-bytes must be positive")
    problems = check(Path(__file__).resolve().parents[2], args.max_bytes)
    for problem in problems:
        print(problem)
    raise SystemExit(int(bool(problems)))
