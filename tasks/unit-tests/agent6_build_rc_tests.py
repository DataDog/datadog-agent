import os
import subprocess
import sys
import tempfile
import textwrap
import unittest
from pathlib import Path


ROOT = Path(__file__).resolve().parents[2]
LAUNCHER = (
    "from tools.ci.agent6_build_rc import run; import sys; sys.exit(run(sys.argv[2:], timeout=float(sys.argv[1])))"
)
PROMPT = "This task will create tags for 6.53.3-rc.8 on the current commit: 3294d31a5e8 release. Is this OK? [y/N] "


class TestAgent6BuildRCConfirmation(unittest.TestCase):
    def run_helper(self, code, timeout=5, **extra_env):
        env = os.environ.copy()
        env.pop("CI_COMMIT_SHA", None)
        env.pop("CI_COMMIT_TITLE", None)
        env.update(extra_env)
        return subprocess.run(
            [sys.executable, "-c", LAUNCHER, str(timeout), sys.executable, "-u", "-c", code],
            cwd=ROOT,
            env=env,
            capture_output=True,
            text=True,
            timeout=timeout + 10,
        )

    def test_waits_for_split_colored_prompt_and_answers_only_once(self):
        code = textwrap.dedent(
            f"""
            import sys, time
            print('starting')
            print('\\x1b[93m' + {PROMPT[:50]!r}, end='', flush=True)
            time.sleep(0.1)
            print({PROMPT[50:]!r} + '\\x1b[0m', end='', flush=True)
            print('answer=' + input())
            print('second=' + repr(sys.stdin.readline()))
            """
        )
        result = self.run_helper(code)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("answer=y", result.stdout)
        self.assertIn("second=''", result.stdout)

    def test_does_not_answer_a_different_prompt(self):
        result = self.run_helper("print('Unexpected prompt [y/N] ', end='', flush=True); input()", timeout=0.3)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("Timed out", result.stderr)

    def test_does_not_answer_an_agent7_prompt(self):
        wrong_prompt = PROMPT.replace("6.53.3", "7.53.3")
        result = self.run_helper(f"print({wrong_prompt!r}, end='', flush=True); input()", timeout=0.3)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("Timed out", result.stderr)

    def test_refuses_a_different_commit(self):
        code = f"print({PROMPT!r}, end='', flush=True); input()"
        result = self.run_helper(code, CI_COMMIT_SHA="1234567890abcdef1234567890abcdef12345678")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("Refusing to tag", result.stderr)

    def test_refuses_a_different_release_version(self):
        code = f"print({PROMPT!r}, end='', flush=True); input()"
        result = self.run_helper(code, CI_COMMIT_TITLE="[release] Update release.json and Go modules for 6.53.3-rc.9")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("Refusing to tag", result.stderr)

    def test_accepts_matching_commit_and_release(self):
        code = f"print({PROMPT!r}, end='', flush=True); print('answer=' + input())"
        result = self.run_helper(
            code,
            CI_COMMIT_SHA="3294d31a5e8a3b4a84ddc1ac11e899b3299a18d5",
            CI_COMMIT_TITLE="[release] Update release.json and Go modules for 6.53.3-rc.8 (#123)",
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("answer=y", result.stdout)

    def test_exit_without_prompt_fails_even_if_command_succeeds(self):
        result = self.run_helper("print('done')")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("without the expected tag confirmation", result.stderr)

    def test_propagates_failure_after_confirmation(self):
        result = self.run_helper(f"import sys; print({PROMPT!r}, end='', flush=True); input(); sys.exit(23)")
        self.assertEqual(result.returncode, 23, result.stderr)

    def test_invoke_context_does_not_steal_confirmation(self):
        # A real Invoke task recreates the production race: the task's Context
        # has the environment override, but a separately constructed Context
        # does not, just like main's check_base_branch/get_default_branch.
        with tempfile.TemporaryDirectory() as directory:
            Path(directory, "tasks.py").write_text(
                textwrap.dedent(
                    f"""
                    import sys
                    from invoke import Collection, Context, task

                    @task
                    def build_rc(c, release_branch, patch_version=False):
                        assert c.config.run.in_stream == ''
                        Context().run('sleep 0.3', hide=True)
                        print({PROMPT!r}, end='', flush=True)
                        print('answer=' + input())

                    ns = Collection()
                    release = Collection('release')
                    release.add_task(build_rc, name='build-rc')
                    ns.add_collection(release)
                    """
                )
            )
            invoke = [sys.executable, "-m", "invoke", "-e", "release.build-rc", "-r", "6.53.x", "--patch-version"]
            env = {**os.environ, "INVOKE_RUN_IN_STREAM": "", "PYTHONUNBUFFERED": "1"}
            env.pop("CI_COMMIT_SHA", None)
            env.pop("CI_COMMIT_TITLE", None)
            # The old pipeline loses the answer in the new Context.
            old = subprocess.run(
                invoke, input="y\n", cwd=directory, env=env, capture_output=True, text=True, timeout=10
            )
            self.assertNotEqual(old.returncode, 0, old.stdout)
            self.assertIn("EOFError", old.stderr)
            # Execute the actual helper, not a replacement implementation.
            code = textwrap.dedent(
                f"""
                import os, sys
                from tools.ci.agent6_build_rc import run
                os.chdir({directory!r})
                sys.exit(run({invoke!r}, timeout=10))
                """
            )
            result = subprocess.run(
                [sys.executable, "-c", code], cwd=ROOT, env=env, capture_output=True, text=True, timeout=20
            )
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            self.assertIn("answer=y", result.stdout)


if __name__ == "__main__":
    unittest.main()
