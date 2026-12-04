import io
import json
import tempfile
import unittest
from pathlib import Path
from urllib.error import HTTPError

from report_preview_checks import publish


class CheckPublicationTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.output = Path(self.temporary.name)
        self.payloads = [
            {
                "name": "SMP report preview / example",
                "head_sha": "a" * 40,
                "output": {
                    "summary": "### After\n\n| status |\n| --- |\n| ✅ |\n",
                    "text": "### Before\n\nOriginal report",
                },
            }
        ]
        manifest = {
            "base": "b" * 40,
            "head": "a" * 40,
            "cases": [{"name": "example", "changed": True, "head_errors": []}],
        }
        (self.output / "checks.json").write_text(json.dumps(self.payloads))
        (self.output / "manifest.json").write_text(json.dumps(manifest))
        (self.output / "comment.md").write_text("Not yet published.")

    def test_publishes_full_markdown_and_links_the_comment_to_github(self):
        requests = []

        def post(request, timeout):
            self.assertEqual(request.method, "POST")
            self.assertEqual(request.full_url, "https://api.github.com/repos/DataDog/datadog-agent/check-runs")
            self.assertEqual(request.get_header("Authorization"), "Bearer test-token")
            requests.append(json.loads(request.data))
            return io.BytesIO(b'{"html_url":"https://github.com/DataDog/datadog-agent/runs/123"}')

        url = publish(self.output, "DataDog/datadog-agent", "test-token", post)
        self.assertEqual(requests, self.payloads)
        body = (self.output / "comment.md").read_text()
        self.assertIn(f"[View rendered cases on GitHub]({url})", body)
        self.assertIn("1 synthetic reports · 1 changed", body)
        self.assertNotIn("test-token", body)

    def test_permission_failure_does_not_claim_checks_were_published(self):
        def denied(request, timeout):
            raise HTTPError(request.full_url, 403, "Forbidden", {}, None)

        with self.assertRaises(HTTPError):
            publish(self.output, "DataDog/datadog-agent", "test-token", denied)
        self.assertEqual((self.output / "comment.md").read_text(), "Not yet published.")


if __name__ == "__main__":
    unittest.main()
