"""Synthetic classifier contract tests; no weights, GPU or patient data."""

import asyncio
import json
import sys
from pathlib import Path
from types import SimpleNamespace

import numpy as np
import pytest
import torch
from pydicom.dataset import Dataset

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))
import logic
from logic import CustomPredictionService
from utils.http_utils import Config

CONFIG = Config(**json.loads((ROOT / "models/config.json").read_text(encoding="utf-8")))
CLASS_MAPPING = {head: {v: k for k, v in classes.items()}
                 for head, classes in json.loads((ROOT / "models/class_mapping.json").read_text(encoding="utf-8")).items()}


def head_outputs(rows):
    """Head outputs (after softmax/sigmoid) of a batch; each row overrides a left coronary diagnostic contrast run."""
    out = {k: [] for k in ["phase3", "main_structure", "projection", "contrast_t", "dominance_t", "stent_soft", "angles"]}
    for row in rows:
        device, not_coronary = row.get("device", 0.01), row.get("not_coronary", 0.01)
        out["phase3"].append([1 - device - not_coronary, device, not_coronary])
        out["main_structure"].append(np.eye(12)[row.get("structure", 0)])
        out["projection"].append(np.eye(12)[row.get("projection", 0)])
        out["contrast_t"].append(row.get("contrast", 0.99))
        out["dominance_t"].append(row.get("dominance", 0.1))
        out["stent_soft"].append(row.get("stent", 0.0))
        out["angles"].append(row.get("angles", [0.0, 1.0, 0.0, 1.0]))
    return {k: np.asarray(v, dtype=np.float32) for k, v in out.items()}


def install(monkeypatch, model, size=1, workers=1):
    monkeypatch.setattr(CustomPredictionService, "config",
                        CONFIG.model_copy(update={"forward_batch_size": size, "preprocess_workers": workers}), raising=False)
    monkeypatch.setattr(CustomPredictionService, "class_mapping", CLASS_MAPPING, raising=False)
    monkeypatch.setattr(CustomPredictionService, "models", {logic.MODEL_KEY: model})


def prediction(uid, timestamp, stent="absent", main="Left Coronary", contrast="yes"):
    return {"sop_instance_uid": uid, "series_time": timestamp, "stent_presence": stent,
            "main_structure": main, "contrast_agent": contrast}


def test_complete_study_chronology_accepts_times_without_fraction():
    service = CustomPredictionService()
    rows = [prediction("3", "12:02:00"), prediction("1", "12:00:00"),
            prediction("2", "12:01:00.123", "present"),
            prediction("4", "12:03:00", main="Right Coronary")]
    result = service._assign_procedure_status(rows)
    assert [r["sop_instance_uid"] for r in result] == ["1", "2", "3", "4"]
    assert [r["status"] for r in result] == ["diagnostic", "PCI", "POST_PCI", "diagnostic"]


@pytest.mark.parametrize("timestamp", [None, "", "12:00", "120000", "25:00:00"])
def test_incomplete_or_invalid_time_does_not_become_diagnostic(timestamp):
    with pytest.raises(ValueError):
        CustomPredictionService()._assign_procedure_status([prediction("1", timestamp)])


def test_ambiguous_tied_pci_timing_fails_closed():
    with pytest.raises(ValueError, match="Ambiguous PCI timing"):
        CustomPredictionService()._assign_procedure_status([
            prediction("1", "12:00:00", "present"), prediction("2", "12:00:00")])


def _batch_service(monkeypatch, forward_batch_size, preprocess_workers=1):
    service = CustomPredictionService()
    calls = []

    def model(batch):
        # every video is filled with its own index, so a row's output identifies the video it came from
        calls.append(tuple(batch.shape))
        index = [int(v) for v in batch[:, 0, 0, 0]]
        return head_outputs([{"structure": int(i >= 3), "contrast": i % 2} for i in index])

    install(monkeypatch, model, forward_batch_size, preprocess_workers)
    monkeypatch.setattr(service, "_process_dicom", lambda d: torch.full((16, 4, 4), float(d.Index)))
    dicoms = []
    for i in range(5):
        d = Dataset()
        d.SeriesInstanceUID, d.SOPInstanceUID, d.SeriesTime, d.Index = "1.2.3", f"1.2.3.{i+1}", f"12000{i}", i
        dicoms.append(d)
    return service, dicoms, calls


@pytest.mark.parametrize("size, workers, shapes", [
    (1, 1, [(1, 16, 4, 4)] * 5),
    (2, 1, [(2, 16, 4, 4), (2, 16, 4, 4), (1, 16, 4, 4)]),
    (8, 4, [(5, 16, 4, 4)]),
    (1, 8, [(1, 16, 4, 4)] * 5),  # the shipped setting: parallel preparation, one video per forward
    (2, 3, [(2, 16, 4, 4), (2, 16, 4, 4), (1, 16, 4, 4)]),
])
def test_forward_batches_keep_request_order_and_sop_identity(monkeypatch, size, workers, shapes):
    service, dicoms, calls = _batch_service(monkeypatch, size, workers)
    results = service._run_inference(dicoms, ["1.2.3"] * 5)
    assert calls == shapes
    assert [r["sop_instance_uid"] for r in results] == [f"1.2.3.{i+1}" for i in range(5)]
    assert all(r["series_instance_uid"] == r["dicom_name"] == "1.2.3" for r in results)
    # the same labels whatever the batch size: each row is read from its own video
    assert [r["main_structure"] for r in results] == ["Left Coronary"] * 3 + ["Right Coronary"] * 2
    assert [r["contrast_agent"] for r in results] == ["no", "yes", "no", "yes", "no"]
    assert [r["series_time"] for r in results] == [f"12:00:0{i}" for i in range(5)]


def test_a_model_returning_fewer_rows_than_videos_fails(monkeypatch):
    service, dicoms, _ = _batch_service(monkeypatch, 8)
    full = CustomPredictionService.models[logic.MODEL_KEY]
    monkeypatch.setattr(CustomPredictionService, "models", {logic.MODEL_KEY: lambda b: {k: v[:1] for k, v in full(b).items()}})
    with pytest.raises(ValueError, match="different number of predictions"):
        service._run_inference(dicoms, ["1.2.3"] * 5)


def test_declared_forward_batch_size_is_the_configured_one():
    from utils.http_utils import Config
    declared = json.loads((ROOT / "data/model_info.json").read_text(encoding="utf-8"))["preprocessingContract"]
    assert declared["forwardBatchSize"] == Config.model_fields["forward_batch_size"].default == 1
    assert Config.model_fields["preprocess_workers"].default == 8
    assert 'declared_contract.get("forwardBatchSize") != config.forward_batch_size' in (ROOT / "main.py").read_text(encoding="utf-8")


def labels(**row):
    return logic.video_labels(head_outputs([row]), 0, CLASS_MAPPING, CONFIG.phase_rule)


def test_label_strings_and_order_are_the_released_ones():
    names = ["Left Coronary", "Right Coronary", "Other", "Graft", "Catheter", "Femoral", "LV", "TAVR", "Aorta", "Radial",
             "TEE probe", "Pigtail"]
    assert [labels(structure=i)["main_structure"] for i in range(12)] == names
    # training order: ap, ap_caudal, ap_cranial, lao_*, other, rao_*
    projections = ["AP", "AP Caudal", "AP Cranial", "LAO Caudal", "LAO Cranial", "LAO Lateral", "LAO Straight", "Other",
                   "RAO Caudal", "RAO Cranial", "RAO Lateral", "RAO Straight"]
    assert [labels(projection=i)["projection"] for i in range(12)] == projections
    assert CLASS_MAPPING["phase"] == {0: "diagnostic", 1: "device", 2: "not_coronary"}


def test_every_video_has_every_field():
    assert labels() == {
        "contrast_agent": "yes", "main_structure": "Left Coronary", "stent_presence": "absent", "dominance": "right_dominant",
        "dominance_left_probability": 0.1, "phase": "diagnostic",
        "phase_probabilities": {"diagnostic": 0.98, "device": 0.01, "not_coronary": 0.01},
        "main_structure_model": "Left Coronary", "projection": "AP", "projection_angles": {"primary": 0.0, "secondary": 0.0},
        "stent_probability": 0.0}


def test_stent_presence_follows_the_phase_and_never_the_stent_head():
    old_stent = labels(stent=0.99)
    assert (old_stent["stent_presence"], old_stent["stent_probability"], old_stent["phase"]) == ("absent", 0.99, "diagnostic")
    device = labels(device=0.2, stent=0.0)
    assert (device["stent_presence"], device["phase"]) == ("present", "device")
    assert labels(device=0.997, not_coronary=0.0, contrast=0.1)["stent_presence"] == "present"


def test_unknown_run_has_no_contrast_and_no_stent():
    row = labels(device=0.9, contrast=0.1)
    assert (row["phase"], row["contrast_agent"], row["stent_presence"]) == ("unknown", "no", "absent")


def test_a_not_coronary_run_never_carries_a_coronary_main_structure(monkeypatch):
    row = labels(structure=1, not_coronary=0.6, device=0.3)
    assert (row["phase"], row["main_structure"], row["main_structure_model"], row["stent_presence"]) == (
        "not_coronary", "Other", "Right Coronary", "absent")
    assert labels(structure=3, device=0.9)["main_structure"] == "Graft"
    monkeypatch.setattr(logic, "NOT_CORONARY_MAIN_STRUCTURE", None)
    assert labels(structure=1, not_coronary=0.6)["main_structure"] == "Right Coronary"


def test_response_invariants_hold_for_any_probabilities():
    rng = np.random.default_rng(0)
    for _ in range(3000):
        p = rng.dirichlet([0.3, 0.3, 0.3])
        row = labels(device=p[1], not_coronary=p[2], contrast=rng.random(), structure=int(rng.integers(0, 4)),
                     stent=rng.random(), dominance=rng.random())
        assert (row["phase"] == "device") == (row["stent_presence"] == "present")
        assert row["phase"] != "unknown" or row["contrast_agent"] == "no"
        assert row["phase"] == "not_coronary" or row["main_structure"] in logic.CORONARY_STRUCTURES
        assert row["phase"] != "not_coronary" or row["main_structure"] not in logic.CORONARY_STRUCTURES
        assert abs(sum(row["phase_probabilities"].values()) - 1) < 0.01


def test_angles_are_degrees_from_sine_and_cosine():
    def angles(primary, secondary):
        p, s = np.deg2rad([primary, secondary])
        return labels(angles=[np.sin(p), np.cos(p), np.sin(s), np.cos(s)]).get("projection_angles")

    assert angles(-30, 25) == {"primary": -30.0, "secondary": 25.0}
    assert angles(120, -40) == {"primary": 120.0, "secondary": -40.0}
    assert angles(0, 120) is None  # outside the range of a C-arm


@pytest.mark.parametrize("p, label", [(0.119203, "right_dominant"), (0.5, "left_dominant"), (0.49999998, "left_dominant"),
                                      (0.499999, "right_dominant")])
def test_dominance_label_agrees_with_the_returned_probability(p, label):
    row = labels(dominance=p)
    assert row["dominance"] == label and (row["dominance_left_probability"] >= 0.5) == (label == "left_dominant")


def test_non_finite_output_fails(monkeypatch):
    service, dicoms, _ = _batch_service(monkeypatch, 1)
    full = CustomPredictionService.models[logic.MODEL_KEY]
    monkeypatch.setattr(CustomPredictionService, "models",
                        {logic.MODEL_KEY: lambda b: {**full(b), "stent_soft": np.array([np.nan])}})
    with pytest.raises(ValueError, match="non-finite"):
        service._run_inference(dicoms, ["1.2.3"] * 5)


def test_invalid_input_cannot_return_a_partial_success():
    with pytest.raises(ValueError, match="valid, uniquely identified"):
        asyncio.run(CustomPredictionService()._handle_json_output(
            SimpleNamespace(seriesInstanceImages={0: {0: "invalid-base64"}})))


def test_unknown_head_labels_cannot_be_assigned_diagnostic_status():
    row = prediction("1", "12:00:00")
    row["stent_presence"] = None
    with pytest.raises(ValueError, match="complete procedure label"):
        CustomPredictionService()._assign_procedure_status([row])


def test_loaded_model_is_not_loaded_again(monkeypatch):
    monkeypatch.setattr(CustomPredictionService, "is_initialized", True)
    CustomPredictionService().load_model(None)


def test_json_response_keeps_labels_as_text_and_the_dominance_probability_as_a_number():
    from utils.http_utils import JsonPredictionResponse
    row = {**labels(dominance=0.814933), "series_time": "12:00:00", "status": "diagnostic"}
    out = JsonPredictionResponse(predictions=[row]).model_dump()["predictions"][0]
    assert out == row
    assert out["dominance_left_probability"] == 0.814933 and out["dominance"] == "left_dominant"
    assert out["series_time"] == "12:00:00" and isinstance(out["main_structure"], str)


def test_proxy_waits_as_long_as_the_gateway_for_a_complete_study():
    """A study is classified in one request; nginx's default 60 s read timeout failed a 37-video study."""
    conf = (ROOT / "nginx.conf").read_text(encoding="utf-8")
    for directive in ("proxy_read_timeout", "proxy_send_timeout"):
        values = [line.split()[1].rstrip(";") for line in conf.splitlines() if line.strip().startswith(directive)]
        assert values == ["300s"], directive  # api-pacs predictionClient waits 5 minutes


# --- 1.0.5: videos sharing one SeriesTime (exported/converted runs) ---------------------------------------------

from datetime import time as tm
from logic import chronology_times


def _video(i, series_time, acquisition=None, content=None):
    d = Dataset()
    d.SeriesInstanceUID, d.SOPInstanceUID, d.SeriesTime, d.Index = f"1.2.{i}", f"1.2.{i}.1", series_time, i
    if acquisition is not None:
        d.AcquisitionTime = acquisition
    if content is not None:
        d.ContentTime = content
    return d


def _labelled_service(monkeypatch, stents):
    """Model stub: Left Coronary, contrast yes; a device in the video indices in ``stents``."""
    service = CustomPredictionService()
    install(monkeypatch, lambda batch: head_outputs([{"device": 0.9 if int(batch[0, 0, 0, 0]) in stents else 0.01}]))
    monkeypatch.setattr(service, "_process_dicom", lambda d: torch.full((16, 4, 4), float(d.Index)))
    return service


def _classify(service, dicoms, undetermined=False):
    predictions = service._run_inference(dicoms, [str(d.SeriesInstanceUID) for d in dicoms])
    return service._assign_procedure_status(predictions, undetermined_on_ambiguity=undetermined)


def test_chronology_uses_series_time_without_ties():
    entries = [(tm(16, 38, 24), tm(16, 38, 20), None), (tm(16, 40), None, None)]
    assert chronology_times(entries) == [(tm(16, 38, 24), "SeriesTime"), (tm(16, 40), "SeriesTime")]


def test_chronology_resolves_a_tie_with_distinct_acquisition_times_only_for_the_tied_group():
    entries = [(tm(16, 38, 24), tm(16, 39, 7, 114000), tm(1)), (tm(16, 38, 24), tm(16, 38, 20, 281000), tm(2)),
               (tm(17), tm(9), None)]
    assert chronology_times(entries) == [(tm(16, 39, 7, 114000), "AcquisitionTime"),
                                         (tm(16, 38, 20, 281000), "AcquisitionTime"), (tm(17), "SeriesTime")]


@pytest.mark.parametrize("acquisitions, expected", [
    ([None, tm(16, 39)], "ContentTime"),           # one AcquisitionTime missing
    ([tm(16, 39), tm(16, 39)], "ContentTime"),     # identical AcquisitionTimes
])
def test_chronology_falls_back_to_distinct_content_times_for_the_whole_group(acquisitions, expected):
    entries = [(tm(16, 38, 24), acquisitions[0], tm(16, 40)), (tm(16, 38, 24), acquisitions[1], tm(16, 41))]
    assert [source for _, source in chronology_times(entries)] == [expected] * 2


@pytest.mark.parametrize("acquisitions, contents", [
    ([None, None], [None, None]),
    ([tm(16, 39), tm(16, 39)], [tm(16, 40), tm(16, 40)]),
    ([tm(16, 39), None], [tm(16, 40), None]),
])
def test_chronology_keeps_the_shared_series_time_without_usable_distinct_times(acquisitions, contents):
    entries = [(tm(16, 38, 24), a, c) for a, c in zip(acquisitions, contents)]
    assert chronology_times(entries) == [(tm(16, 38, 24), "SeriesTime")] * 2


def test_exported_study_with_one_series_time_is_ordered_by_acquisition_time(monkeypatch):
    # Request order differs from acquisition order; video 2 (stent) was acquired second.
    service = _labelled_service(monkeypatch, stents={2})
    dicoms = [_video(1, "163824", "163939.615", "163940"), _video(2, "163824", "163907.114", "163908"),
              _video(3, "163824", "163820.281", "163821"), _video(4, "163824", "164012", "164013")]
    result = _classify(service, dicoms)
    assert [r["sop_instance_uid"] for r in result] == ["1.2.3.1", "1.2.2.1", "1.2.1.1", "1.2.4.1"]
    assert [r["status"] for r in result] == ["diagnostic", "PCI", "POST_PCI", "POST_PCI"]
    assert all(r["series_time"] == "16:38:24" and r["chronology_source"] == "AcquisitionTime" for r in result)
    assert [r["chronology_time"] for r in result] == ["16:38:20.281000", "16:39:07.114000", "16:39:39.615000", "16:40:12"]


@pytest.mark.parametrize("acquisitions", [[None, None], ["163907", "163907"], ["163907", "1639"]])
def test_tie_without_usable_acquisition_or_content_times_stays_ambiguous(monkeypatch, acquisitions):
    service = _labelled_service(monkeypatch, stents={2})
    dicoms = [_video(1, "163824", acquisitions[0]), _video(2, "163824", acquisitions[1])]
    with pytest.raises(ValueError, match="Ambiguous PCI timing"):
        _classify(service, dicoms)


def test_ambiguous_timing_returns_undetermined_labels_only_on_request(monkeypatch):
    service = _labelled_service(monkeypatch, stents={2})
    dicoms = [_video(1, "163824"), _video(2, "163824")]
    result = _classify(service, dicoms, undetermined=True)
    assert [r["status"] for r in result] == ["undetermined"] * 2
    assert all(r["status_reason"] == "ambiguous_acquisition_order" for r in result)
    assert [r["stent_presence"] for r in result] == ["absent", "present"]
    assert all(r["main_structure"] == "Left Coronary" and r["contrast_agent"] == "yes" for r in result)


def test_undetermined_request_does_not_change_an_orderable_study(monkeypatch):
    service = _labelled_service(monkeypatch, stents={2})
    dicoms = [_video(1, "163800"), _video(2, "163900"), _video(3, "164000")]
    assert [r["status"] for r in _classify(service, dicoms, undetermined=True)] == ["diagnostic", "PCI", "POST_PCI"]


def test_study_without_shared_series_time_keeps_its_previous_predictions(monkeypatch):
    """No new field and the same order/status whatever AcquisitionTime says."""
    service = _labelled_service(monkeypatch, stents={2})
    dicoms = [_video(1, "163800", "170000"), _video(2, "163900", "160000"), _video(3, "164000")]
    result = _classify(service, dicoms)
    assert [r["sop_instance_uid"] for r in result] == ["1.2.1.1", "1.2.2.1", "1.2.3.1"]
    assert [r["status"] for r in result] == ["diagnostic", "PCI", "POST_PCI"]
    assert all(set(r) == set(labels()) | {"series_time", "dicom_name", "series_instance_uid", "sop_instance_uid", "status"}
               for r in result)


def _dicom_base64(d):
    import base64
    from io import BytesIO
    from pydicom.dataset import FileMetaDataset
    from pydicom.uid import ExplicitVRLittleEndian
    meta = FileMetaDataset()
    meta.MediaStorageSOPClassUID, meta.MediaStorageSOPInstanceUID = "1.2.840.10008.5.1.4.1.1.12.1", d.SOPInstanceUID
    meta.TransferSyntaxUID = ExplicitVRLittleEndian
    d.file_meta = meta
    del d.Index
    buffer = BytesIO()
    d.save_as(buffer, enforce_file_format=True)
    return base64.b64encode(buffer.getvalue()).decode()


@pytest.mark.parametrize("metadata, fails", [(None, True), ({}, True), ({"ambiguousTimingStatus": "other"}, True),
                                             ({"ambiguousTimingStatus": "undetermined"}, False)])
def test_json_request_opts_in_to_undetermined_status_through_additional_metadata(monkeypatch, metadata, fails):
    service = _labelled_service(monkeypatch, stents={2})
    videos = [_video(1, "163824"), _video(2, "163824")]
    monkeypatch.setattr(service, "_process_dicom", lambda d: torch.full((16, 4, 4), float(d.SeriesInstanceUID[-1])))
    request = SimpleNamespace(seriesInstanceImages={i: {0: _dicom_base64(v)} for i, v in enumerate(videos)},
                              additionalMetadata=metadata)
    if fails:
        with pytest.raises(ValueError, match="Ambiguous PCI timing"):
            asyncio.run(service._handle_json_output(request))
    else:
        rows = asyncio.run(service._handle_json_output(request))["predictions"]
        assert [r["status"] for r in rows] == ["undetermined"] * 2


def test_declared_contract_advertises_chronology_and_undetermined_status():
    info = json.loads((ROOT / "data/model_info.json").read_text(encoding="utf-8"))
    assert info["version"] == "2.0.0"
    assert info["preprocessingContract"]["chronologyTime"] == "series-time-ties-by-acquisition-time-v1"
    assert info["preprocessingContract"]["ambiguousTimingStatus"] == "undetermined-on-request"


# --- 2.0.0: phases and chronology ------------------------------------------------------------------------------


def _study(monkeypatch, rows):
    """Runs acquired one minute apart, in the given order."""
    service = CustomPredictionService()
    install(monkeypatch, lambda batch: head_outputs([rows[int(batch[0, 0, 0, 0])]]))
    monkeypatch.setattr(service, "_process_dicom", lambda d: torch.full((16, 4, 4), float(d.Index)))
    return _classify(service, [_video(i, f"16{i:02d}00") for i in range(len(rows))])


UNKNOWN, DEVICE, DEVICE_NO_CONTRAST = {"device": 0.9, "contrast": 0.1}, {"device": 0.9}, {
    "device": 0.998, "not_coronary": 0.0, "contrast": 0.1}


def test_unknown_run_never_starts_post_pci(monkeypatch):
    result = _study(monkeypatch, [{}, UNKNOWN, {}, {}])
    assert [r["phase"] for r in result] == ["diagnostic", "unknown", "diagnostic", "diagnostic"]
    assert [r["status"] for r in result] == ["diagnostic"] * 4
    assert result[1]["contrast_agent"] == "no"  # the consumer's contrast requirement excludes it


@pytest.mark.parametrize("device", [DEVICE, DEVICE_NO_CONTRAST])
def test_only_a_device_run_starts_post_pci_and_only_on_its_artery(monkeypatch, device):
    result = _study(monkeypatch, [{}, device, {}, {"structure": 1}, UNKNOWN, {"stent": 0.99}])
    assert [r["status"] for r in result] == ["diagnostic", "PCI", "POST_PCI", "diagnostic", "diagnostic", "POST_PCI"]
    # post-PCI comes from the order of the runs; the model's phase of those runs stays diagnostic
    assert [r["phase"] for r in result] == ["diagnostic", "device", "diagnostic", "diagnostic", "unknown", "diagnostic"]


def test_old_stent_or_not_coronary_device_does_not_start_post_pci(monkeypatch):
    result = _study(monkeypatch, [{"stent": 0.99}, {"device": 0.3, "not_coronary": 0.6}, {"structure": 3, "device": 0.9}, {}])
    assert [r["status"] for r in result] == ["diagnostic"] * 4


def test_one_image_is_refused(monkeypatch):
    service, dicoms, _ = _batch_service(monkeypatch, 1)
    monkeypatch.setattr(service, "_process_dicom", lambda d: None)
    with pytest.raises(ValueError, match="multi-frame"):
        service._run_inference(dicoms, ["1.2.3"] * 5)
