#!/usr/bin/env python3
# Copyright 2026 The Agent Substrate Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

import datetime
import os
import re
import subprocess
import sys

CURRENT_YEAR = datetime.date.today().year

COPYRIGHT_RE = re.compile(r"Copyright\s+(\d{4})\s+The Agent Substrate Authors\b")

APACHE_HEADER = [
    'Licensed under the Apache License, Version 2.0 (the "License");',
    "you may not use this file except in compliance with the License.",
    "You may obtain a copy of the License at",
    "http://www.apache.org/licenses/LICENSE-2.0",
    "Unless required by applicable law or agreed to in writing, software",
    'distributed under the License is distributed on an "AS IS" BASIS,',
    "WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.",
    "See the License for the specific language governing permissions and",
    "limitations under the License.",
]

SKIP_EXTENSIONS = {
    ".gif",
    ".ico",
    ".jpeg",
    ".jpg",
    ".json",
    ".md",
    ".mp4",
    ".otf",
    ".pdf",
    ".png",
    ".svg",
    ".ttf",
    ".txt",
    ".woff",
    ".woff2",
}

SKIP_FILENAMES = {
    ".gitignore",
    "LICENSE",
    "NOTICE",
    "OWNERS",
    "go.mod",
    "go.sum",
}


def strip_comment(line: str) -> str:
    line = line.strip()
    if line.startswith("//"):
        line = line[2:]
    elif line.startswith("#"):
        line = line[1:]
    return line.strip()


def has_valid_header(path: str) -> bool:
    try:
        with open(path, encoding="utf-8") as f:
            lines = [strip_comment(f.readline()) for _ in range(30)]
    except (OSError, UnicodeDecodeError) as exc:
        print(f"error reading {path}: {exc}", file=sys.stderr)
        return False

    found_copyright = False
    header_idx = 0
    for line in lines:
        if not line:
            continue
        if not found_copyright:
            match = COPYRIGHT_RE.search(line)
            if match and 2026 <= int(match.group(1)) <= CURRENT_YEAR:
                found_copyright = True
            continue
        if header_idx < len(APACHE_HEADER) and APACHE_HEADER[header_idx] in line:
            header_idx += 1

    return found_copyright and header_idx == len(APACHE_HEADER)


def main() -> int:
    output = subprocess.check_output(
        ["git", "ls-files", "-z", "--cached", "--others", "--exclude-standard"],
        text=True,
    )
    failed = []
    for path in output.split("\0"):
        if not path or os.path.islink(path) or not os.path.isfile(path):
            continue
        _, ext = os.path.splitext(path)
        if ext in SKIP_EXTENSIONS or os.path.basename(path) in SKIP_FILENAMES:
            continue
        if not has_valid_header(path):
            failed.append(path)

    if failed:
        print("FAIL: missing or invalid license header:", file=sys.stderr)
        for path in failed:
            print(path, file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
