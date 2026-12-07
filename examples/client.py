#!/usr/bin/env python3
"""Minimal client for the OpenEverest DuckDB external client API."""

import argparse
import json
import os
import sys
import urllib.error
import urllib.parse
import urllib.request


class Client:
    def __init__(self, base_url: str, access_key: str, namespace: str, endpoint: str):
        if urllib.parse.urlparse(base_url).scheme != "https":
            raise ValueError("the client API URL must use HTTPS")
        self.base_url = base_url.rstrip("/")
        self.access_key = access_key
        self.namespace = namespace
        self.endpoint = endpoint
        self.session = None
        self.opener = urllib.request.build_opener(_HTTPSOnlyRedirects())

    def request(self, method: str, path: str, body=None, token: str | None = None):
        data = None if body is None else json.dumps(body).encode()
        request = urllib.request.Request(
            self.base_url + path,
            data=data,
            method=method,
            headers={
                "Authorization": f"Bearer {token or self.access_key}",
                **({"Content-Type": "application/json"} if data else {}),
            },
        )
        try:
            with self.opener.open(request) as response:
                return json.load(response)
        except urllib.error.HTTPError as error:
            message = error.read().decode(errors="replace")
            raise RuntimeError(f"{error.code}: {message}") from error

    def connect(self) -> None:
        result = self.request(
            "POST",
            "/sessions",
            {"namespace": self.namespace, "endpoint": self.endpoint},
        )
        self.session = result["accessToken"]

    def query(self, sql: str, query_id: str, page_size: int = 100):
        if self.session is None:
            self.connect()
        prefix = f"/endpoints/{urllib.parse.quote(self.namespace)}/{urllib.parse.quote(self.endpoint)}/queries"
        result = self.request(
            "POST",
            prefix,
            {"id": query_id, "sql": sql, "pageSize": page_size},
            self.session,
        )
        yield result
        cursor = result.get("nextCursor")
        while cursor:
            page = self.request(
                "GET",
                f"{prefix}/{urllib.parse.quote(query_id)}"
                f"?cursor={urllib.parse.quote(cursor)}&pageSize={page_size}",
                token=self.session,
            )
            result = page["result"]
            yield result
            cursor = result.get("nextCursor")


class _HTTPSOnlyRedirects(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, request, file_pointer, code, message, headers, new_url):
        if urllib.parse.urlparse(new_url).scheme != "https":
            raise urllib.error.HTTPError(
                new_url, code, "refusing HTTPS downgrade", headers, file_pointer
            )
        return super().redirect_request(
            request, file_pointer, code, message, headers, new_url
        )


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--url", required=True, help="https://host/client/v1")
    parser.add_argument("--namespace", required=True)
    parser.add_argument("--endpoint", required=True)
    parser.add_argument("--query-id", required=True)
    parser.add_argument("--page-size", type=int, default=100)
    parser.add_argument("sql")
    args = parser.parse_args()
    key = os.environ.get("OPENEVEREST_DUCKDB_ACCESS_KEY")
    if not key:
        parser.error("OPENEVEREST_DUCKDB_ACCESS_KEY is required")
    try:
        client = Client(args.url, key, args.namespace, args.endpoint)
        for page in client.query(args.sql, args.query_id, args.page_size):
            print(json.dumps(page))
    except (RuntimeError, ValueError, KeyError, json.JSONDecodeError) as error:
        print(error, file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
