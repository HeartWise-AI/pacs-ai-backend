"""utils/private_log.py: one source, the same file in every model that uses it."""

import unittest
from pathlib import Path

REPOSITORY_ROOT = Path(__file__).resolve().parents[2]
CANONICAL = REPOSITORY_ROOT / "inference-model-template" / "utils" / "private_log.py"
MODELS = REPOSITORY_ROOT / "inference-models"
USERS = ("DeepCORO-JEPA", "DeepCoro_CLIP/generic", "DeepCoro_CLIP/cardio_syntax")


class PrivateLogCopiesTest(unittest.TestCase):
    def test_copies_are_identical_to_the_template(self):
        self.assertEqual({p.parents[1] for p in MODELS.glob("**/utils/private_log.py")}, {MODELS / m for m in USERS})
        for model in USERS:
            with self.subTest(model=model):
                self.assertEqual((MODELS / model / "utils" / "private_log.py").read_bytes(), CANONICAL.read_bytes())

    def test_every_model_with_it_covers_its_answers_and_runs_the_shared_tests(self):
        for model in USERS:
            with self.subTest(model=model):
                self.assertIn("\ninstall_private_errors(app)\n", (MODELS / model / "main.py").read_text(encoding="utf-8"))
                self.assertIn("from private_log_suite import *", (MODELS / model / "tests" / "test_private_logs.py").read_text(encoding="utf-8"))


if __name__ == "__main__":
    unittest.main()
