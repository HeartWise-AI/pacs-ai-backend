"""The sameOutputsAs check, with two pretend images: Docker is replaced, the comparison and the worker are not."""

import base64
import copy
import importlib.util
import io
import json
import shutil
import signal
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

from scripts import same_outputs, same_outputs_worker

REPOSITORY_ROOT = Path(__file__).resolve().parents[2]
SCRIPTS = REPOSITORY_ROOT / "scripts"
MODEL = REPOSITORY_ROOT / "inference-models" / "DeepRV-CLIP"
MANIFEST = json.loads((MODEL / "data" / "model_info.json").read_text(encoding="utf-8"))
WEIGHTS = MANIFEST["provenance"]["weightsSha256"]
REPOSITORY = "heartwisehub/deeprv-clip"
NEW, OLD_DIGEST = f"{REPOSITORY}:9.0.1", "sha256:" + "e" * 64
OLD_TAG, OLD = f"{REPOSITORY}:9.0.0", f"{REPOSITORY}@{OLD_DIGEST}"
BLOCK = {"version": "9.0.0", "checkedFor": "9.0.1"}


def answer(probability=0.25, version="9.0.0", **extra):
    predictions = {"Outcome": {"probability": probability, "threshold": 0.5, "diagnosis": "normal"}, **extra}
    return {"status": 200, "answer": {"success": True, "message": "ok", "data": {
        "predictions": predictions, "modelVersion": version, "timestamp": version}}}


def predictions_of(value):
    return value["answer"]["data"]["predictions"]


class Docker:
    """Two images that differ in their version only, until a test changes one of them."""

    def __init__(self):
        self.commands, self.missing = [], set()
        self.images = {image: {
            "labels": {"org.opencontainers.image.version": version, "ai.heartwise.model.weights.sha256": WEIGHTS},
            "contents": {"files": {"models/model.pt": WEIGHTS, "models/class_mapping.json": "1" * 64,
                                   "models/network.py": "3" * 64},
                         "code": {"logic.py: Service.run": "4" * 64}, "packages": {"torch": "2.11.0"},
                         "environment": {"PATH": "5" * 64}},
            "predict": {"modelInfo": {"modelId": MANIFEST["modelId"], "version": version,
                                      "provenance": {"weightsSha256": WEIGHTS}},
                        "answers": [answer(version=version), answer(0.75, version)]},
            "replay": {"documented": {"report example, candidate 0": answer(version=version)},
                       "drawn": {f"report example, candidate 0, drawn outputs {n}": answer(n / 10, version) for n in range(10)}},
        } for image, version in ((OLD, "9.0.0"), (NEW, "9.0.1"))}
        self.containers = {}

    def run(self, command, *, check=True):
        self.commands.append(command)
        result, code = "", 0
        if command[1:3] == ("manifest", "inspect"):
            code = int(command[-1] in self.missing)
            result = {"Descriptor": {"digest": OLD_DIGEST}}
        elif "{{json .Config}}" in command:
            result = {"Entrypoint": None, "Cmd": ["serve", "it"]}
        elif command[1] == "pull" or command[1:3] == ("image", "inspect"):
            code = int(command[-1] in self.missing)
        elif command[1] == "run" and "--detach" in command:
            self.containers[command[command.index("--name") + 1]] = command[command.index("timeout") + 1]
        elif command[1] == "run":
            index = next(index for index, value in enumerate(command) if value.endswith("same_outputs_worker.py"))
            image, step = command[command.index("timeout") + 1], command[index + 1]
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
            self.assertIn("--rm", command)
            self.assertLessEqual(int(command[command.index("--cpus") + 1]), 8)
            self.assertEqual("32g", command[command.index("--memory") + 1])
            limit = command[command.index("--entrypoint") + 1:][:4]  # it stops by itself if this process is killed
            self.assertEqual("timeout", limit[0])
            self.assertTrue(0 < int(limit[3]) <= same_outputs.TOTAL_SECONDS)
        self.assertEqual(("serve", "it"), next(command for command in started if "--detach" in command)[-2:])
        removed = {command[-1] for command in self.docker.commands if command[1:3] == ("rm", "--force")}
        self.assertEqual({command[command.index("--name") + 1] for command in started}, removed)

    def test_a_local_image_under_the_older_tag_is_left_alone(self):
        self.docker.verify()
        self.assertEqual([("docker", "pull", OLD)], [c for c in self.docker.commands if c[1] == "pull"])
        self.assertEqual([("docker", "manifest", "inspect", "--verbose", OLD_TAG)],
                         [command for command in self.docker.commands if OLD_TAG in command])

    def test_the_time_of_the_whole_comparison_is_limited(self):
        with mock.patch.object(same_outputs, "TOTAL_SECONDS", 0), mock.patch.object(
                same_outputs.Containers.__init__, "__defaults__", (0,)):
            self.refused("took more than 0 minutes")

    def test_a_cancelled_job_removes_the_container(self):
        run = self.docker.run

        def cancelled(command, **options):
            if command[1] == "exec":
                signal.raise_signal(signal.SIGTERM)
            return run(command, **options)

        self.docker.run = cancelled
        with self.assertRaises(SystemExit):
            self.docker.verify()
        self.assertEqual("--force", self.docker.commands[-1][2])
        self.assertIn(self.docker.commands[-1][-1], self.docker.containers)
        self.assertEqual(signal.SIG_DFL, signal.getsignal(signal.SIGTERM))

    def test_the_older_image_is_removed_only_when_it_was_not_there_before(self):
        removal = ("docker", "image", "rm", OLD)
        self.docker.verify()
        self.assertNotIn(removal, self.docker.commands)
        run = self.docker.run

        def absent(command, **options):
            if command == ("docker", "image", "inspect", OLD):
                return subprocess.CompletedProcess(command, 1, "", "")
            return run(command, **options)

        self.docker.run = absent
        self.docker.verify()
        self.assertIn(removal, self.docker.commands)

    def test_a_missing_older_image_is_refused(self):
        self.docker.missing.add(OLD_TAG)
        self.refused("9.0.0 is not available to compare with: manifest unknown")
        self.assertFalse([command for command in self.docker.commands if command[1] == "run"])

    def test_other_weights_are_refused(self):
        self.docker.images[OLD]["labels"]["ai.heartwise.model.weights.sha256"] = "0" * 64
        self.refused("release 9.0.0 has other weights")
        self.docker = Docker()
        self.docker.images[OLD]["contents"]["files"]["models/model.pt"] = "0" * 64  # the label is right, the file is not
        self.refused("does not hold the weights")

    def test_an_image_of_another_version_or_model_is_refused(self):
        self.docker.images[OLD]["labels"]["org.opencontainers.image.version"] = "8.9.9"
        self.refused("labelled as version 8.9.9")
        self.docker = Docker()
        self.docker.images[OLD]["predict"]["modelInfo"]["modelId"] = "Other"
        self.refused("the image serves Other 9.0.0")

    def test_changed_model_files_code_packages_and_environment_are_refused(self):
        for part, name, message in (
            ("files", "models/class_mapping.json", "packaged model files .* differ: models/class_mapping.json"),
            ("files", "models/network.py", "network code.* differ: models/network.py"),
            ("code", "logic.py: Service.run", "can use a GPU.* differ: logic.py: Service.run"),
            ("packages", "torch", "installed packages differ: torch"),
            ("environment", "CUBLAS_WORKSPACE_CONFIG", "environment variables .* differ: CUBLAS"),
        ):
            with self.subTest(name):
                self.docker = Docker()
                self.docker.images[NEW]["contents"][part][name] = "other"
                self.refused(message)
                self.assertFalse(self.docker.containers)  # no prediction is run for nothing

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
                        first = "report example, candidate 0, drawn outputs 0"
                        self.docker.images[OLD]["replay"][step][first] = answer()
                        image["replay"][step][first] = answers[0] = answer(version="9.0.1")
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

    def test_a_replay_that_ignores_the_drawn_outputs_is_refused(self):
        """Two examples with different results, or a timestamp, are not a sign that anything was drawn."""
        for image, version in ((OLD, "9.0.0"), (NEW, "9.0.1")):
            drawn = {}
            for n in range(6):
                name = f"{('report', 'predict')[n % 2]} example, candidate 0, drawn outputs {n}"
                drawn[name] = answer(0.1 + n % 2, version)
                drawn[name]["answer"]["data"]["timestamp"] = str(n)
            self.docker.images[image]["replay"]["drawn"] = drawn
        self.refused("do not change the results for report example, candidate 0")

    def test_a_skipped_study_is_not_a_prediction(self):
        for skipped in ({"skipReason": "no_clips"}, {"clipsUsed": 0}):
            with self.subTest(skipped):
                self.docker = Docker()
                for image in (OLD, NEW):
                    predictions_of(self.docker.images[image]["predict"]["answers"][1]).update(skipped)
                self.refused("gave no prediction for synthetic study 2")

    def test_a_failed_step_is_refused(self):
        with mock.patch.object(self.docker, "run", side_effect=lambda command, **_: subprocess.CompletedProcess(
                command, 0, json.dumps({"error": "KeyError: 'x'", "Descriptor": {"digest": OLD_DIGEST}}), "")):
            self.refused("contents failed in .*KeyError")

    def test_a_model_without_a_replay_is_refused(self):
        with self.assertRaisesRegex(same_outputs.SameOutputsError, "no report-chain replay"):
            same_outputs.compare_images(REPOSITORY_ROOT / "inference-models" / "CATH-EF", OLD, NEW, BLOCK, "9.0.1",
                                        WEIGHTS, self.docker.run)

    def test_identity_is_skipped_at_its_own_path_only(self):
        def found(old, new, path="answer.data.predictions"):
            for key in reversed(path.split(".")):
                old, new = {key: old}, {key: new}
            return same_outputs.difference(old, new, ("1.0.0", "1.0.1"))

        self.assertIsNone(found({"version": "1.0.0"}, {"version": "1.0.1"}))
        self.assertIsNone(found({"seconds": 1.5}, {"seconds": 2.5}))
        self.assertIsNone(found({"timestamp": "a"}, {"timestamp": "b"}, "answer.data"))
        self.assertIsNone(found([float("nan")], [float("nan")]))
        for old, new in (
            ({"version": "cal1"}, {"version": "cal2"}),
            ({"calibration": {"version": "1.0.0"}}, {"calibration": {"version": "1.0.1"}}),
            ({"qrs": {"seconds": 1.5}}, {"qrs": {"seconds": 2.5}}),
            ({"qrs": {"timestamp": 1}}, {"qrs": {"timestamp": 2}}),
            ({"head": {"provenance": "a"}}, {"head": {"provenance": "b"}}),
            ({"seconds": 1.5}, {}), ({"seconds": 1.5}, {"seconds": None}), ([1], [1.0]), ([0], [False]),
        ):
            with self.subTest(old):
                self.assertIsNotNone(found(old, new))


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

    def contents(self, app):
        """Without the packages: the test environment has its own."""
        code = ("import json, sys; from pathlib import Path; import same_outputs_worker as worker; "
                "worker.APP = Path(sys.argv[1]); worker.MODELS = worker.APP / 'models'; print(json.dumps(worker.contents()))")
        done = subprocess.run([sys.executable, "-B", "-c", code, str(app)], cwd=SCRIPTS, text=True, capture_output=True,
                              check=True)
        return json.loads(done.stdout)

    def changed(self, model, edits):
        """What `contents` finds when `edits` {file: (old text, new text)} are made to the model."""
        app = self.app(model=model)
        before = self.contents(app)
        for name, (old, new) in edits.items():
            source = (app / name).read_text(encoding="utf-8")
            self.assertIn(old, source)
            (app / name).write_text(source.replace(old, new), encoding="utf-8")
        after = self.contents(app)
        return {name for part in ("files", "code") for name in {**before[part], **after[part]}
                if before[part].get(name) != after[part].get(name)}

    def test_code_that_only_a_gpu_would_run_must_be_identical(self):
        """This CPU gives the same numbers for all of these, and a GPU does not."""
        models = REPOSITORY_ROOT / "inference-models"
        study = "models/deepcoro_model/integrated_study.py"
        self.assertEqual({study}, self.changed(models / "DeepCORO-JEPA", {study: ("torch.bfloat16", "torch.float16")}))
        encoder = "models/echoalign/encoder.py"
        self.assertEqual({encoder}, self.changed(models / "EchoAlign", {encoder: ("bfloat16", "float16")}))
        self.assertEqual({"logic.py: CustomPredictionService._run_inference"}, self.changed(
            MODEL, {"logic.py": ("            videos: list[np.ndarray] = []\n",
                                 "            videos: list[np.ndarray] = []\n            torch.set_float32_matmul_precision('high')\n")}))

    def test_code_that_reads_the_outputs_of_the_network_must_be_identical(self):
        """These functions name no GPU library, but get tensors that are still on the GPU. There, a sigmoid taken
        before float() is rounded to bfloat16; on this CPU everything is float32 and the numbers are equal."""
        models = REPOSITORY_ROOT / "inference-models"
        self.assertEqual({"logic.py: CustomPredictionService.postprocess"}, self.changed(models / "DeepCORO-JEPA", {
            "logic.py": (".float().sigmoid().cpu()", ".sigmoid().float().cpu()")}))
        self.assertEqual({"logic.py: CustomPredictionService._attribution"}, self.changed(models / "DeepCORO-SCAD", {
            "logic.py": ("head.weight.detach().float()", "head.weight.detach()")}))
        for method in ("float", "cpu", "detach", "sigmoid", "softmax"):
            with self.subTest(method):
                source = f"def read(output):\n    return output.{method}()\n"
                self.assertEqual({"read"}, set(same_outputs_worker.gpu_code(source)))

    def test_side_logic_of_jepa_must_be_identical(self):
        self.assertEqual({"explain.py"}, self.changed(REPOSITORY_ROOT / "inference-models" / "DeepCORO-JEPA", {
            "explain.py": ("want = segment_side(g, dominance_side)", "want = segment_side(g, None)")}))

    def test_report_code_may_change(self):
        self.assertEqual(set(), self.changed(REPOSITORY_ROOT / "inference-models" / "DeepCORO-JEPA", {
            "logic.py": ("No video could be extracted", "No video was found"),
            "report_html.py": ("<h2", "<h3"),
        }))

    @unittest.skipUnless(importlib.util.find_spec("pydicom"), "pydicom is not installed")
    def test_jepa_gets_the_views_and_dominance_that_study_service_sends(self):
        sys.path.insert(0, str(SCRIPTS))
        self.addCleanup(sys.path.remove, str(SCRIPTS))
        import pydicom
        import same_outputs_worker as worker

        single, several = worker.requests("XA", 3, True)
        self.assertEqual({}, single["additionalMetadata"])
        metadata = several["additionalMetadata"]
        uids = [str(pydicom.dcmread(io.BytesIO(base64.b64decode(run["1"]))).SOPInstanceUID)
                for run in several["seriesInstanceImages"].values()]
        self.assertEqual(uids, [view["sopInstanceUID"] for view in metadata["coronaryViews"]])
        self.assertEqual({"Left Coronary", "Right Coronary"}, {view["viewLabel"] for view in metadata["coronaryViews"]})
        self.assertEqual({"call", "method", "leftVotes", "rightVotes", "videoCount", "meanLeftProbability"},
                         set(metadata["coronaryDominance"]))
        self.assertEqual({}, worker.requests("XA", 3, False)[1]["additionalMetadata"])

    @unittest.skipUnless(importlib.util.find_spec("pydicom"), "pydicom is not installed")
    def test_synthetic_studies_are_valid_and_repeatable(self):
        import pydicom
        sys.path.insert(0, str(SCRIPTS))
        self.addCleanup(sys.path.remove, str(SCRIPTS))
        import same_outputs_worker as worker

        for modality in same_outputs.SYNTHETIC_MODALITIES:
            with self.subTest(modality):
                built = worker.requests(modality, 2, False)
                self.assertEqual([1, 2], [len(request["seriesInstanceImages"]) for request in built])
                first = base64.b64decode(built[0]["seriesInstanceImages"]["1"]["1"])
                dataset = pydicom.dcmread(io.BytesIO(first))
                self.assertEqual((modality, "SYNTHETIC"), (dataset.Modality, str(dataset.PatientID)))
                data = dataset.waveform_array(0) if modality == "ECG" else dataset.pixel_array
                self.assertGreater(data.std(), 1)
        self.assertEqual(built, copy.deepcopy(worker.requests(modality, 2, False)))


if __name__ == "__main__":
    unittest.main()
