"""The coronary report drawing: one source, the same file in every container that uses it."""

import unittest
from pathlib import Path

MODELS = Path(__file__).resolve().parents[2] / "inference-models"
CANONICAL = MODELS / "DeepCORO-JEPA"
COPIES = [MODELS / "DeepCoro_CLIP" / "generic"]
SHARED = ("coronary_report.py", "final_reading.py")


class CoronaryReportCopiesTest(unittest.TestCase):
    def test_copies_are_identical_to_the_deepcoro_jepa_files(self):
        for model in COPIES:
            for name in SHARED:
                self.assertEqual((model / name).read_bytes(), (CANONICAL / name).read_bytes(), f"{model.name}/{name}")

    def test_every_container_with_the_drawing_is_checked(self):
        self.assertEqual({p.parent for p in MODELS.rglob("coronary_report.py")}, {CANONICAL, *COPIES})


if __name__ == "__main__":
    unittest.main()
