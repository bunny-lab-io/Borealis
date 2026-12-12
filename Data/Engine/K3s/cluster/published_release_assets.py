"""Read immutable GitHub release metadata and download its exact assets."""
import contextlib
import datetime
import json
import re
import urllib.error
import urllib.parse
import urllib.request


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def request(url, accept, token):
    headers = {"Accept": accept, "User-Agent": "Borealis-release-cache", "Accept-Encoding": "identity"}
    if token:
        headers["Authorization"] = "Bearer " + token
    opener = urllib.request.build_opener(NoRedirect)
    return opener.open(urllib.request.Request(url, headers=headers), timeout=60)


def metadata(url, token):
    with request(url, "application/vnd.github+json", token) as response:
        raw = response.read((2 << 20) + 1)
    if len(raw) > 2 << 20:
        raise ValueError("oversized GitHub release metadata")
    return json.loads(raw)


def download(asset, output, token, *, public_asset=False):
    try:
        url = asset["browser_download_url"] if public_asset else asset["url"]
        response = request(url, "application/octet-stream", "" if public_asset else token)
    except urllib.error.HTTPError as exc:
        with contextlib.closing(exc):
            location = exc.headers.get("Location", "")
            target = urllib.parse.urlsplit(location)
            if (exc.code != 302 or len(location) > 8192 or target.scheme != "https"
                    or target.netloc != "release-assets.githubusercontent.com" or target.fragment
                    or not target.path.startswith("/github-production-release-asset/")):
                raise ValueError("release asset response unavailable") from None
        response = request(location, "application/octet-stream", "")
    with response, output.open("xb") as writer:
        if response.status != 200 or response.headers.get("Content-Encoding") not in (None, "identity"):
            raise ValueError("invalid release asset encoding")
        remaining = asset["size"]
        while remaining:
            data = response.read(min(remaining, 1 << 20))
            if not data:
                raise ValueError("truncated release asset")
            writer.write(data)
            remaining -= len(data)
        if response.read(1):
            raise ValueError("excess release asset bytes")


def release_assets(repo, tag, sha, token):
    if (not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_.-]{0,99}/[A-Za-z0-9][A-Za-z0-9_.-]{0,99}", repo)
            or not re.fullmatch(r"[0-9]{4}\.[0-9]{1,2}\.[0-9]+(?:\.[0-9]+)?(?:-rc\.[1-9][0-9]*)?", tag)
            or not re.fullmatch(r"[0-9a-f]{40}", sha)):
        raise ValueError("invalid release selector")
    api = "https://api.github.com/repos/" + repo
    release = metadata(api + "/releases/tags/" + tag, token)
    if (release["tag_name"] != tag or release["draft"] is not False or release["immutable"] is not True
            or release["prerelease"] is not ("-rc." in tag) or not release["published_at"]
            or not 1 <= len(release["assets"]) <= 100):
        raise ValueError("published release identity or channel mismatch")
    datetime.datetime.fromisoformat(release["published_at"].replace("Z", "+00:00"))
    ref = metadata(api + "/git/ref/tags/" + tag, token)
    if ref["ref"] != "refs/tags/" + tag:
        raise ValueError("release reference mismatch")
    obj = ref["object"]
    for _ in range(4):
        if obj["type"] == "commit":
            break
        if obj["type"] != "tag" or not re.fullmatch(r"[0-9a-f]{40}", obj["sha"]):
            raise ValueError("unsupported release tag object")
        obj = metadata(api + "/git/tags/" + obj["sha"], token)["object"]
    if obj["type"] != "commit" or obj["sha"] != sha:
        raise ValueError("tag does not resolve to approved commit")
    assets, ids = {}, set()
    for a in release["assets"]:
        name = a["name"]
        if not name.startswith("borealis-node-"):
            continue
        if (not re.fullmatch(r"borealis-node-[a-z0-9][a-z0-9.-]{0,160}", name) or name in assets
                or type(a["id"]) is not int or a["id"] <= 0 or a["id"] in ids or a["state"] != "uploaded"
                or a["url"] != api + "/releases/assets/" + str(a["id"])
                or a["browser_download_url"] != f"https://github.com/{repo}/releases/download/{tag}/{name}"
                or type(a["size"]) is not int or not 0 < a["size"] < 2 << 30
                or not re.fullmatch(r"sha256:[0-9a-f]{64}", a["digest"])):
            raise ValueError("invalid or ambiguous immutable release asset")
        assets[name] = a
        ids.add(a["id"])
    if "borealis-node-bootstrap-linux-amd64.json" not in assets or "borealis-node-bootstrap-linux-amd64.tar.gz" not in assets:
        raise ValueError("missing immutable bootstrap publication")
    return assets
