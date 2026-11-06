import os
from pathlib import Path
import subprocess
import tempfile
import unittest


class SetupTest(unittest.TestCase):
    def run_setup(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            kubectl = root / "kubectl"
            manifests, calls = root / "manifests", root / "calls"
            # The fake kubectl records every command line, renders the Secret it
            # is asked to create from stdin, and keeps what is applied.
            kubectl.write_text(
                "#!/bin/sh\n"
                "printf '%s\\n' \"$*\" >> \"$CALL_LOG\"\n"
                "if [ \"$1\" = apply ]; then cat >> \"$MANIFEST_LOG\"; fi\n"
                "case \" $* \" in *' create secret '*) printf 'secret-data: '; cat; printf '\\n';; esac\n")
            kubectl.chmod(0o700)
            env = dict(os.environ, KUBECTL=str(kubectl), MANIFEST_LOG=str(manifests), CALL_LOG=str(calls),
                       UPTEST_CLOUD_CREDENTIALS='{"endpoint":"https://busbar.test","token":"credential-sentinel"}')
            subprocess.run(["bash", str(Path(__file__).with_name("setup.sh"))],
                           env=env, check=True, capture_output=True, stdin=subprocess.DEVNULL, timeout=60)
            return manifests.read_text(), calls.read_text()

    def test_provider_groups(self):
        manifests, _ = self.run_setup()
        self.assertIn("apiVersion: busbar.crossplane.io/v1beta1", manifests)
        self.assertIn("apiVersion: busbar.m.crossplane.io/v1beta1", manifests)
        self.assertNotIn("template.", manifests)

    def test_credentials_stay_off_the_command_line(self):
        manifests, calls = self.run_setup()
        self.assertNotIn("credential-sentinel", calls)
        self.assertIn("credential-sentinel", manifests)
        self.assertIn("create secret generic provider-secret", calls)
        self.assertIn("--from-file=credentials=/dev/stdin", calls)
        # Both provider configs read the key the Secret is created with.
        self.assertEqual(manifests.count("name: provider-secret"), 2)
        self.assertEqual(manifests.count("key: credentials"), 2)


if __name__ == "__main__":
    unittest.main()
