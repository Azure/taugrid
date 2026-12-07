#!/usr/bin/env python3
# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

import argparse
import hashlib
import importlib.util
import json
from pathlib import Path
import re
import tarfile

SHA = re.compile(r"[0-9a-f]{40}")
DIGEST = re.compile(r"[0-9a-f]{64}")
STABLE = re.compile(r"(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)")


def load_release_artifacts():
    path = Path(__file__).with_name("release_artifacts.py")
    spec = importlib.util.spec_from_file_location("release_artifacts", path)
    if spec is None or spec.loader is None:
        raise ValueError("release artifact verifier is unavailable")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def load_release(directory, commit, version, charts, product_charts):
    if SHA.fullmatch(commit) is None:
        raise ValueError("release source commit must be a full lowercase SHA")
    if STABLE.fullmatch(version) is None:
        raise ValueError("release version must be stable X.Y.Z")
    manifest = json.loads((directory / "release-manifest.json").read_text())
    if set(manifest) != {"commit", "version", "charts", "packages"}:
        raise ValueError("release manifest fields are invalid")
    if manifest["commit"] != commit or manifest["version"] != version:
        raise ValueError("release manifest source or version mismatch")
    if set(manifest["charts"]) != set(charts):
        raise ValueError("release manifest chart set is invalid")
    for name, chart in manifest["charts"].items():
        if set(chart) != {"version", "source_tree"}:
            raise ValueError(f"release manifest chart fields are invalid: {name}")
        if STABLE.fullmatch(str(chart["version"])) is None:
            raise ValueError(f"release manifest chart version is invalid: {name}")
        if SHA.fullmatch(str(chart["source_tree"])) is None:
            raise ValueError(f"release manifest source tree is invalid: {name}")
        if name in product_charts and chart["version"] != version:
            raise ValueError(f"release manifest product version mismatch: {name}")
    expected_packages = {
        f"{name}-{chart['version']}.tgz"
        for name, chart in manifest["charts"].items()
    }
    if set(manifest["packages"]) != expected_packages:
        raise ValueError("release manifest package set is invalid")
    if any(
        DIGEST.fullmatch(str(digest)) is None
        for digest in manifest["packages"].values()
    ):
        raise ValueError("release manifest package digest is invalid")
    return {
        "commit": manifest["commit"],
        "version": manifest["version"],
        "charts": manifest["charts"],
    }


def normalized_chart(data, name, product_charts):
    if name in product_charts:
        return data
    revision = re.compile(
        rb"^  " + re.escape(b"org.opencontainers.image.revision") + rb":.*\n?",
        re.MULTILINE,
    )
    normalized, replacements = revision.subn(b"", data, count=1)
    if replacements != 1:
        raise ValueError(f"release revision annotation not found: {name}")
    return normalized


def archive_contents(path, chart, product_charts):
    contents = {}
    with tarfile.open(path, mode="r:gz") as archive:
        for member in archive:
            if (
                member.name.startswith("/")
                or ".." in Path(member.name).parts
                or member.name in contents
            ):
                raise ValueError(f"unsafe or duplicate archive entry: {member.name}")
            if member.isdir():
                contents[member.name] = ("directory", member.mode)
            elif member.isfile():
                data = archive.extractfile(member).read()
                if member.name == f"{chart}/Chart.yaml":
                    data = normalized_chart(data, chart, product_charts)
                contents[member.name] = (
                    "file",
                    member.mode,
                    hashlib.sha256(data).hexdigest(),
                )
            else:
                raise ValueError(f"unsupported archive entry: {member.name}")
    return contents


def main():
    verifier = load_release_artifacts()
    parser = argparse.ArgumentParser()
    parser.add_argument("command", choices=("directory", "archive"))
    parser.add_argument("--directory", type=Path, required=True)
    parser.add_argument("--commit", required=True)
    parser.add_argument("--version", required=True)
    parser.add_argument("--chart", choices=verifier.CHARTS)
    parser.add_argument("--archive", type=Path)
    parser.add_argument("--expected", type=Path)
    args = parser.parse_args()
    release = load_release(
        args.directory,
        args.commit,
        args.version,
        verifier.CHARTS,
        verifier.PRODUCT_CHARTS,
    )
    try:
        if args.command == "directory":
            if args.chart is not None or args.archive is not None:
                raise ValueError("directory verification does not accept an archive")
            verifier.verify_directory(args.directory, release)
        else:
            if args.chart is None or args.archive is None or args.expected is None:
                raise ValueError(
                    "archive verification requires a chart, archive, and expected package"
                )
            verifier.verify_chart(args.archive.read_bytes(), args.chart, release)
            if archive_contents(
                args.archive, args.chart, verifier.PRODUCT_CHARTS
            ) != archive_contents(
                args.expected, args.chart, verifier.PRODUCT_CHARTS
            ):
                raise ValueError(
                    f"archive contents differ from sealed candidate: {args.chart}"
                )
    except verifier.ReleaseError as error:
        raise ValueError(str(error)) from error


if __name__ == "__main__":
    try:
        main()
    except (
        AttributeError,
        ImportError,
        KeyError,
        OSError,
        tarfile.TarError,
        TypeError,
        ValueError,
        json.JSONDecodeError,
    ) as error:
        raise SystemExit(f"protected chart packages: {error}") from error
