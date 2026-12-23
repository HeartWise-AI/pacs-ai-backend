"""The sameOutputsAs check, with two pretend images: Docker is replaced, the comparison and the worker are not."""

import base64
import copy
import importlib.util
import io
import json
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

from scripts import same_outputs

REPOSITORY_ROOT = Path(__file__).resolve().parents[2]
SCRIPTS = REPOSITORY_ROOT / "scripts"
MODEL = REPOSITORY_ROOT / "inference-models" / "DeepRV-CLIP"
MANIFEST = json.loads((MODEL / "data" / "model_info.json").read_text(encoding="utf-8"))
WEIGHTS = MANIFEST["provenance"]["weightsSha256"]
REPOSITORY = "heartwisehub/deeprv-clip"
NEW, OLD = f"{REPOSITORY}:9.0.1", f"{REPOSITORY}:9.0.0"
BLOCK = {"version": "9.0.0", "checkedFor": "9.0.1"}


def answer(probability=0.25, version="9.0.0", **extra):
    predictions = {"Outcome": {"probability": probability, "threshold": 0.5, "diagnosis": "normal"}, **extra}
    return {"status": 200, "answer": {"success": True, "message": "ok", "data": {
        "predictions": predictions, "modelVersion": version, "timestamp": version}}}


class Docker:
    """Two images that differ in their version only, until a test changes one of them."""

    def __init__(self):
        self.commands, self.missing = [], set()
        self.images = {image: {
            "labels": {"org.opencontainers.image.version": version, "ai.heartwise.model.weights.sha256": WEIGHTS},
            "files": {"model.pt": WEIGHTS, "class_mapping.json": "1" * 64},
            "predict": {"modelInfo": {"modelId": MANIFEST["modelId"], "version": version,
                                      "provenance": {"weightsSha256": WEIGHTS}},
                        "answers": [answer(version=version), answer(0.75, version)]},
            "replay": {"documented": {"report example, candidate 0": answer(version=version)},
                       "drawn": {f"drawn {n}": answer(n / 10, version) for n in range(10)}},
        } for image, version in ((OLD, "9.0.0"), (NEW, "9.0.1"))}
        self.containers = {}

    def run(self, command, *, check=True):
        self.commands.append(command)
        result, code = "", 0
        if command[1] == "pull" or command[1:3] == ("image", "inspect"):
            code = int(command[-1] in self.missing)
        elif command[1] == "run" and "--detach" in command:
            self.containers[command[command.index("--name") + 1]] = command[-1]
        elif command[1] == "run":
            index = next(index for index, value in enumerate(command) if value.endswith("same_outputs_worker.py"))
            image, step = command[index - 1], command[index + 1]
            result = {"result": [{"outputMode": "JSON"}] if step == "requests" else self.images[image][step]}
        elif command[1] == "exec":
            result = {"result": self.images[self.containers[command[2]]]["predict"]}
        if check and code:
            raise AssertionError(command)
        return subprocess.CompletedProcess(command, code, json.dumps(result), "manifest unknown" if code else "")

    def inspect(self, image):
        return "sha256:" + "d" * 64, self.images[image]["labels"], []

    def verify(self):
        return same_outputs.verify(MODEL, NEW, REPOSITORY, BLOCK, "9.0.1", WEIGHTS, self.run, self.inspect)


class SameOutputsTests(unittest.TestCase):
    def setUp(self):
        self.docker = Docker()

    def refused(self, message):
        with self.assertRaisesRegex(same_outputs.SameOutputsError, message):
            self.docker.verify()

    def test_equal_images_pass_whatever_their_version_and_timestamps(self):
        self.assertIn("results of 9.0.1 equal those of 9.0.0 exactly", self.docker.verify())
        started = [command for command in self.docker.commands if command[1] == "run"]
        for command in started:
            self.assertIn("CUDA_VISIBLE_DEVICES=", command)
            self.assertEqual("none", command[command.index("--network") + 1])
            self.assertNotIn("--gpus", command)
        removed = {command[-1] for command in self.docker.commands if command[1:3] == ("rm", "--force")}
        self.assertEqual({command[command.index("--name") + 1] for command in started}, removed)

    def test_the_older_image_is_removed_only_when_it_was_not_there_before(self):
        removal = ("docker", "image", "rm", OLD)
        self.docker.verify()
        self.assertNotIn(removal, self.docker.commands)
        run = self.docker.run

        def absent(command, **options):
            if command[1:3] == ("image", "inspect"):
                return subprocess.CompletedProcess(command, 1, "", "")
            return run(command, **options)

        self.docker.run = absent
        self.docker.verify()
        self.assertIn(removal, self.docker.commands)

    def test_a_missing_older_image_is_refused(self):
        self.docker.missing.add(OLD)
        self.refused("9.0.0 is not available to compare with: manifest unknown")
        self.assertFalse([command for command in self.docker.commands if command[1] == "run"])

    def test_other_weights_are_refused(self):
        self.docker.images[OLD]["labels"]["ai.heartwise.model.weights.sha256"] = "0" * 64
        self.refused("release 9.0.0 has other weights")
        self.docker = Docker()
        self.docker.images[OLD]["files"]["model.pt"] = "0" * 64  # the label is right, the file is not
        self.refused("does not hold the weights")

    def test_an_image_of_another_version_or_model_is_refused(self):
        self.docker.images[OLD]["labels"]["org.opencontainers.image.version"] = "8.9.9"
        self.refused("labelled as version 8.9.9")
        self.docker = Docker()
        self.docker.images[OLD]["predict"]["modelInfo"]["modelId"] = "Other"
        self.refused("the image serves Other 9.0.0")

    def test_a_changed_threshold_file_is_refused(self):
        self.docker.images[NEW]["files"]["class_mapping.json"] = "2" * 64
        self.refused("packaged model files differ .*: class_mapping.json")

    def test_any_changed_value_is_refused(self):
        def change(name, value):
            return lambda predictions: predictions["Outcome"].update({name: value})

        for edit, message in (
            (change("probability", 0.25000000000000006), "Outcome.probability: 0.25 became 0.25000000000000006"),
            (change("threshold", 0.49), "Outcome.threshold: 0.5 became 0.49"),
            (change("diagnosis", "abnormal"), 'Outcome.diagnosis: "normal" became "abnormal"'),
            (change("new", None), "Outcome.new was added"),
            (lambda predictions: predictions["Outcome"].pop("threshold"), "Outcome.threshold was removed"),
        ):
            for step, where in (("predict", "predictions differ for study 1"),
                                ("documented", "report-chain examples differ"), ("drawn", "drawn network outputs")):
                with self.subTest(message, step=step):
                    self.docker = Docker()
                    image = self.docker.images[NEW]
                    answers = image["predict"]["answers"] if step == "predict" else list(image["replay"][step].values())
                    if step == "drawn":
                        self.docker.images[OLD]["replay"][step]["drawn 0"] = answer()
                        image["replay"][step]["drawn 0"] = answers[0] = answer(version="9.0.1")
                    edit(answers[0]["answer"]["data"]["predictions"])
                    self.refused(f"{where}.*{message}")

    def test_a_model_that_answers_nothing_proves_nothing(self):
        for image in (OLD, NEW):
            self.docker.images[image]["predict"]["answers"][0]["answer"]["data"]["predictions"] = {}
        self.refused("gave no prediction for synthetic study 1")
        self.docker = Docker()
        for image in (OLD, NEW):
            replay = self.docker.images[image]["replay"]
            replay["drawn"] = {name: {"status": 500, "answer": {"success": False}} for name in replay["drawn"]}
        self.refused("rejects most of the drawn network outputs")
        self.docker = Docker()
        for image, version in ((OLD, "9.0.0"), (NEW, "9.0.1")):
            self.docker.images[image]["replay"]["drawn"] = {f"drawn {n}": answer(version=version) for n in range(3)}
        self.refused("do not change the results")

    def test_a_failed_step_is_refused(self):
        with mock.patch.object(self.docker, "run", side_effect=lambda command, **_: subprocess.CompletedProcess(
                command, 0, json.dumps({"error": "KeyError: 'x'"}), "")):
            self.refused("files failed in .*KeyError")

    def test_a_model_without_a_replay_is_refused(self):
        with self.assertRaisesRegex(same_outputs.SameOutputsError, "no report-chain replay"):
            same_outputs.compare_images(REPOSITORY_ROOT / "inference-models" / "PanEcho", OLD, NEW, BLOCK, "9.0.1",
                                        WEIGHTS, self.docker.run)

    def test_only_the_release_version_is_skipped(self):
        versions = ("1.0.0", "1.0.1")
        self.assertIsNone(same_outputs.difference({"version": "1.0.0"}, {"version": "1.0.1"}, versions))
        self.assertIn("version", same_outputs.difference({"version": "cal1"}, {"version": "cal2"}, versions))
        self.assertIn("became", same_outputs.difference([1], [1.0], versions))
        self.assertIn("became", same_outputs.difference([0], [False], versions))
        self.assertIsNone(same_outputs.difference([float("nan")], [float("nan")], versions))


class WorkerTests(unittest.TestCase):
    """The worker runs as it does in an image, on a copy of the model's code."""

    def app(self, edit=None, model=MODEL):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        app = Path(folder.name) / "app"
        shutil.copytree(model, app)
        if edit is not None:
            source = (app / "logic.py").read_text(encoding="utf-8")
            self.assertIn(edit[0], source)
            (app / "logic.py").write_text(source.replace(*edit), encoding="utf-8")
        return app

    def replay(self, app, model=MODEL):
        examples = app.parent / "examples.json"
        examples.write_text(json.dumps(
            {"model": model.name, "examples": same_outputs._examples(model, model.name)}), encoding="utf-8")
        code = ("import json, sys; from pathlib import Path; import same_outputs_worker as worker; "
                "out, sys.stdout = sys.stdout, sys.stderr; worker.APP = Path(sys.argv[1]); worker.SWEEPS = 60; "
                "print(json.dumps(worker.replay(sys.argv[2])), file=out)")
        done = subprocess.run([sys.executable, "-B", "-c", code, str(app), str(examples)], cwd=SCRIPTS, text=True,
                              capture_output=True, check=False)
        self.assertEqual(0, done.returncode, done.stderr[-2000:])
        return json.loads(done.stdout)

    def test_a_threshold_changed_in_the_code_is_found_by_the_drawn_outputs(self):
        original = self.replay(self.app())
        self.assertEqual(original, self.replay(self.app()))
        results = {json.dumps(value["answer"]) for value in original["drawn"].values()}
        self.assertGreater(len(results), 50)

        changed = self.replay(self.app(("prob >= threshold", "prob >= threshold + 0.05")))
        self.assertEqual(original["documented"], changed["documented"])  # the examples alone would miss it
        with self.assertRaisesRegex(same_outputs.SameOutputsError, "differ"):
            same_outputs._compare_answers(original["drawn"], changed["drawn"], ("1", "2"), "results")

    def test_two_processes_draw_the_same_outputs(self):
        """JEPA's replay went through a set, whose order differs between two processes: equal images were refused."""
        model = REPOSITORY_ROOT / "inference-models" / "DeepCORO-JEPA"
        app = self.app(model=model)
        self.assertEqual(self.replay(app, model), self.replay(app, model))

    @unittest.skipUnless(importlib.util.find_spec("pydicom"), "pydicom is not installed")
    def test_synthetic_studies_are_valid_and_repeatable(self):
        import pydicom
        sys.path.insert(0, str(SCRIPTS))
        self.addCleanup(sys.path.remove, str(SCRIPTS))
        import same_outputs_worker as worker

        for modality in same_outputs.SYNTHETIC_MODALITIES:
            with self.subTest(modality):
                built = worker.requests(modality, 2)
                self.assertEqual([1, 2], [len(request["seriesInstanceImages"]) for request in built])
                first = base64.b64decode(built[0]["seriesInstanceImages"]["1"]["1"])
                dataset = pydicom.dcmread(io.BytesIO(first))
                self.assertEqual((modality, "SYNTHETIC"), (dataset.Modality, str(dataset.PatientID)))
                data = dataset.waveform_array(0) if modality == "ECG" else dataset.pixel_array
                self.assertGreater(data.std(), 1)
        self.assertEqual(built, copy.deepcopy(worker.requests(modality, 2)))


if __name__ == "__main__":
    unittest.main()
