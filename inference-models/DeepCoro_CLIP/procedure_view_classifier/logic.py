import os
import json
import cv2
import torch
import base64
import functools
import pydicom
from concurrent.futures import ThreadPoolExecutor
import numpy as np
import re

from io import BytesIO
from typing import List
from datetime import time

from pydicom.pixels.decoders.base import _PIXEL_DATA_DECODERS

from models.procedure_view import (
    ProcedureViewModel,
    VideoEncodingError,
    frames_to_clip,
    to_grayscale,
    to_training_uint8,
    training_video_frames,
)

from utils.dicom_pixels import decode_pixel_array
from utils.http_utils import Config, PredictRequest
from utils.genericLogic import BasePredictionService
from utils.phase_rule import procedure_phase


UNDETERMINED_STATUS = "undetermined"
AMBIGUOUS_TIMING_REASON = "ambiguous_acquisition_order"
# additionalMetadata key a consumer sets to UNDETERMINED_STATUS to receive labels instead of an error
# when the acquisition order cannot be established. Without it, tied PCI timing still fails the request.
AMBIGUOUS_TIMING_REQUEST_KEY = "ambiguousTimingStatus"
CORONARY_STRUCTURES = frozenset({"Left Coronary", "Right Coronary"})
# main_structure returned for a run the phase rule calls not_coronary although the model's top structure is a
# coronary: a consumer that selects on main_structure and ignores phase would otherwise
# send it to DeepCORO-JEPA. main_structure_model keeps the model's label. Set to None to return that label instead.
NOT_CORONARY_MAIN_STRUCTURE = "Other"
MODEL_KEY = "procedure_view"

# A run that cannot be read or classified fails the request, unless the request carries
# additionalMetadata.runErrors = "entries". The run then gets an entry with this status, a code from RUN_ERRORS and
# null class fields. On request only: a consumer that does not know the entries must never act on a partial answer.
RUN_ERRORS_REQUEST_KEY = "runErrors"
RUN_ERRORS_REQUEST_VALUE = "entries"
ERROR_STATUS = "error"
RUN_ERRORS = {
    "invalid_dicom": "Classifier requires valid, uniquely identified DICOM inputs",
    "missing_series_time": "Complete SeriesTime is required for procedure classification",
    "not_multi_frame": "Classifier requires multi-frame video inputs",
    "unreadable_pixels": "The pixel data of this video cannot be read",
    "invalid_output": "Classifier returned non-finite probabilities",
}
CLASS_FIELDS = (
    "main_structure", "contrast_agent", "stent_presence", "dominance", "dominance_left_probability", "phase",
    "phase_probabilities", "main_structure_model", "projection", "projection_angles", "stent_probability",
)


class RunError(ValueError):
    """One run cannot be classified; the other runs of the request still can."""

    def __init__(self, code: str):
        super().__init__(RUN_ERRORS[code])
        self.code = code


OUT_OF_MEMORY = re.compile(
    r"DefaultCPUAllocator|out of memory|not enough memory|insufficient memory|MemoryError|Unable to allocate"
    r"|can(?:'t|not) allocate memory", re.IGNORECASE)


def host_failure(exc: BaseException | None) -> bool:
    """Whether memory, disk or the video encoder failed, also when another exception hides it."""
    seen = set()
    while exc is not None and id(exc) not in seen:
        seen.add(id(exc))
        if isinstance(exc, (MemoryError, VideoEncodingError)):
            return True
        if isinstance(exc, OSError) and exc.errno is not None:  # Pillow's decoding errors are OSErrors without errno
            return True
        if isinstance(exc, cv2.error) and getattr(exc, "code", None) == cv2.Error.StsNoMem:
            return True
        # torch reports it in the text of a RuntimeError, Pillow's codecs in that of an OSError.
        if isinstance(exc, (RuntimeError, OSError)) and OUT_OF_MEMORY.search(str(exc)):
            return True
        exc = exc.__cause__ or exc.__context__
    return False


class DecoderHostFailure(BaseException):
    """Carries a host failure out of pydicom. Not an Exception, because pydicom catches those (guard_decoders)."""

    def __init__(self, error: Exception):
        super().__init__(error)
        self.error = error


# More than OpenJPEG needs at its peak: 32-bit coefficients, wavelet buffers and the output of one frame.
DECODER_BYTES_PER_PIXEL = 32


def decoder_memory_is_short(runner) -> bool:
    """Whether the memory to decode one frame cannot be allocated now."""
    try:
        np.empty(runner.frame_length(unit="pixels") * DECODER_BYTES_PER_PIXEL, np.uint8)
    except MemoryError:
        return True
    return False


def guard_decoders() -> None:
    """Let a host failure inside a pydicom decoder plugin reach the caller.

    pydicom catches every Exception of a plugin, with or without ``decoding_plugin``, and raises a RuntimeError that
    keeps only its text: nothing is left of a bare MemoryError. Pillow reports a failed allocation inside OpenJPEG
    or libjpeg as "broken data stream", like a corrupt file, so after a Pillow error the free memory decides.
    What a plugin decodes is not changed.
    """
    def guard(plugin):
        @functools.wraps(plugin)
        def decode(src, runner):
            try:
                return plugin(src, runner)
            except Exception as exc:
                if host_failure(exc):
                    raise DecoderHostFailure(exc) from exc
                if isinstance(exc, OSError) and decoder_memory_is_short(runner):
                    raise DecoderHostFailure(MemoryError("Not enough memory to decode a frame")) from exc
                raise

        decode.guarded = True
        return decode

    for decoder, _versions in _PIXEL_DATA_DECODERS.values():
        for name, plugin in decoder._available.items():
            if not hasattr(plugin, "guarded"):
                decoder._available[name] = guard(plugin)


guard_decoders()


def decode_video(dicom: pydicom.Dataset) -> np.ndarray:
    """decode_pixel_array, raising a host failure inside a decoder plugin as the plugin raised it."""
    try:
        return decode_pixel_array(dicom)
    except DecoderHostFailure as exc:
        raise exc.error from None


def error_row(code: str, series_time: time | None = None, series_uid: str | None = None, sop_uid: str | None = None) -> dict:
    """Entry of a run without a result. No class field has a default: a consumer cannot read it as a diagnostic run."""
    return {
        **dict.fromkeys(CLASS_FIELDS),
        "series_time": series_time.isoformat() if series_time else None,
        "dicom_name": series_uid, "series_instance_uid": series_uid, "sop_instance_uid": sop_uid,
        "status": ERROR_STATUS, "error": code, "error_message": RUN_ERRORS[code],
    }


def video_labels(outputs: dict[str, np.ndarray], row: int, class_mapping: dict, phase_rule) -> dict:
    """Labels and probabilities of one video from the head outputs (response fields, without its identity)."""

    def label(head: str, index: int) -> str:
        try:
            return class_mapping[head][index]
        except KeyError as exc:
            raise ValueError("Classifier output does not match its label mapping") from exc

    if class_mapping.get("dominance", {}).get(1) != "left_dominant":
        raise ValueError("Dominance head does not match its label mapping")
    phases = outputs["phase3"][row]
    structure = int(np.argmax(outputs["main_structure"][row]))
    contrast = outputs["contrast_t"][row]
    phase = str(procedure_phase(phases[1], phases[2], contrast, structure, phase_rule)[0])
    model_structure = label("main_structure", structure)
    main_structure = model_structure
    if phase == "not_coronary" and model_structure in CORONARY_STRUCTURES and NOT_CORONARY_MAIN_STRUCTURE:
        main_structure = NOT_CORONARY_MAIN_STRUCTURE
    # The label is read from the returned (rounded) value, so the two can never disagree at 0.5.
    left = round(float(outputs["dominance_t"][row]), 6)
    angles = outputs["angles"][row]
    result = {
        "contrast_agent": label("contrast_agent", int(contrast >= 0.5)),
        "main_structure": main_structure,
        # A device in this run, not an old stent: only the phase decides (see stent_probability).
        "stent_presence": "present" if phase == "device" else "absent",
        "dominance": label("dominance", int(left >= 0.5)),
        "dominance_left_probability": left,
        "phase": phase,
        "phase_probabilities": {label("phase", i): round(float(p), 6) for i, p in enumerate(phases)},
        "main_structure_model": model_structure,
        "projection": label("projection", int(np.argmax(outputs["projection"][row]))),
        "projection_angles": {
            "primary": round(float(np.rad2deg(np.arctan2(angles[0], angles[1]))), 2),
            "secondary": round(float(np.rad2deg(np.arctan2(angles[2], angles[3]))), 2),
        },
        "stent_probability": round(float(outputs["stent_soft"][row]), 6),
    }
    if abs(result["projection_angles"]["secondary"]) > 90:
        del result["projection_angles"]  # not a C-arm position
    return result


def chronology_times(entries: list[tuple[time, time | None, time | None]]) -> list[tuple[time, str]]:
    """Effective acquisition time of each video and the tag it comes from.

    ``entries`` holds (SeriesTime, AcquisitionTime, ContentTime) per video of the complete request.
    A video's SeriesTime is used unless other videos share it: exported/converted runs can stamp
    every video with one SeriesTime. The videos sharing one SeriesTime then take their
    AcquisitionTime when every one of them has a complete, distinct value, else their ContentTime
    under the same condition, else they keep the shared SeriesTime (tied PCI timing then still
    fails closed). One tag is used for a whole tied group, never a mix.
    """
    groups: dict[time, list[int]] = {}
    for index, (series_time, _, _) in enumerate(entries):
        groups.setdefault(series_time, []).append(index)
    result = [(series_time, "SeriesTime") for series_time, _, _ in entries]
    for indices in groups.values():
        if len(indices) < 2:
            continue
        for position, source in ((1, "AcquisitionTime"), (2, "ContentTime")):
            values = [entries[i][position] for i in indices]
            if None not in values and len(set(values)) == len(values):
                for i, value in zip(indices, values):
                    result[i] = (value, source)
                break
    return result


class CustomPredictionService(BasePredictionService):
    def load_model(self, config: Config):
        if CustomPredictionService.is_initialized:
            return
        print('Loading model...')
        
        CustomPredictionService.config = config

        with open(os.path.join('models', config.class_mapping)) as f:
            class_mapping = json.load(f)

        CustomPredictionService.class_mapping = {}
        for key, value in class_mapping.items():
            CustomPredictionService.class_mapping[key] = {v:k for k, v in value.items()}      
        
        # Create and load the model
        try:
            CustomPredictionService.model_path = os.path.join(
                'models', CustomPredictionService.config.model_path
            )

            CustomPredictionService.models[MODEL_KEY] = ProcedureViewModel(CustomPredictionService.model_path)
            CustomPredictionService.is_initialized = True
            print('Model loaded')
        except Exception as e:
            print(f"Error loading model: {e}")
            raise e  

    def stop_model(self):
        CustomPredictionService.models.clear()
        CustomPredictionService.is_initialized = False
        if torch.cuda.is_available():
            torch.cuda.empty_cache()

    def _is_valid_base64(self, dicom_base64):
        try:
            if isinstance(dicom_base64, str):
                base64.b64decode(dicom_base64)
                return True
            return False
        except Exception as e:
            return False
                
    def _is_valid_dicom(self, dicom):
        """Check if bytes represent valid DICOM data."""
        try:
            # Check for DICOM magic bytes
            if len(dicom) < 132:
                return False
            
            # DICOM files start with specific bytes
            if dicom[:4] == b'DICM':
                return True
            
            # Check for transfer syntax in first 132 bytes
            if dicom[128:132] in [b'DICM']:
                return True
                
            return False
        except Exception:
            return False
 
 
    def _assign_procedure_status(self, predictions: list[dict], undetermined_on_ambiguity: bool = False) -> list[dict]:
        """Apply the existing PCI chronology rule to the COMPLETE request.

        Videos are ordered by ``chronology_time`` when the prediction carries one (SeriesTime shared by
        several videos, resolved by their AcquisitionTime/ContentTime), otherwise by ``series_time``.
        Missing/malformed time or tied PCI/non-PCI timing cannot safely establish
        diagnostic status, so fail rather than assigning a reassuring default. When the
        caller asked for it (``undetermined_on_ambiguity``), tied timing instead returns
        every video's labels with ``status`` ``undetermined``: no video is called diagnostic.
        """
        def timestamp(row):
            value = row.get("chronology_time", row.get("series_time"))
            if not isinstance(value, str) or not re.fullmatch(r"\d{2}:\d{2}:\d{2}(?:\.\d{1,6})?", value):
                raise ValueError("Complete SeriesTime is required for procedure classification")
            return time.fromisoformat(value)

        ordered = sorted(predictions, key=lambda row: (timestamp(row), row["sop_instance_uid"]))
        by_time = {}
        for row in ordered:
            if row.get("stent_presence") not in {"present", "absent"} or row.get("contrast_agent") not in {"yes", "no"} or not isinstance(row.get("main_structure"), str):
                raise ValueError("Classifier cannot establish a complete procedure label")
            key = (row.get("main_structure"), timestamp(row))
            by_time.setdefault(key, set()).add(row.get("stent_presence"))
        if any("present" in states and "absent" in states for states in by_time.values()):
            if not undetermined_on_ambiguity:
                raise ValueError("Ambiguous PCI timing cannot establish diagnostic status")
            for row in ordered:
                row["status"] = UNDETERMINED_STATUS
                row["status_reason"] = AMBIGUOUS_TIMING_REASON
            return ordered

        pci_seen = set()
        for row in ordered:
            main = row.get("main_structure")
            if row.get("stent_presence") == "present":
                row["status"] = "PCI"
                pci_seen.add(main)
            elif main in pci_seen and row.get("contrast_agent") == "yes":
                row["status"] = "POST_PCI"
            else:
                row["status"] = "diagnostic"
        return ordered

    async def _handle_json_output(self, request: PredictRequest) -> dict:
        """One entry per input, in acquisition order. A bad run fails the request; when the request asks for error
        entries, they come after the good runs, in request order, and the request fails only if every run is bad."""
        metadata = getattr(request, "additionalMetadata", None) or {}
        error_entries = metadata.get(RUN_ERRORS_REQUEST_KEY) == RUN_ERRORS_REQUEST_VALUE
        encoded_runs = [encoded for series in (request.seriesInstanceImages or {}).values() for encoded in series.values()]
        if not encoded_runs:
            raise ValueError("Classifier requires at least one video")
        rows, dicoms, positions, identities = [None] * len(encoded_runs), [], [], set()
        for position, encoded in enumerate(encoded_runs):
            try:
                dicom = self._read_run(encoded)
            except RunError as exc:
                rows[position] = self._bad_run(exc.code, (), error_entries)
                continue
            if str(dicom.SOPInstanceUID) in identities:  # a malformed request, not a bad run
                raise ValueError(RUN_ERRORS["invalid_dicom"])
            identities.add(str(dicom.SOPInstanceUID))
            dicoms.append(dicom)
            positions.append(position)
        results = self._run_inference(dicoms, [str(d.SeriesInstanceUID) for d in dicoms], error_entries)
        for position, row in zip(positions, results):
            rows[position] = row
        errors = [{**row, "input_index": i} for i, row in enumerate(rows) if row.get("status") == ERROR_STATUS]
        if len(errors) == len(rows):
            raise ValueError(errors[0]["error_message"])
        undetermined = metadata.get(AMBIGUOUS_TIMING_REQUEST_KEY) == UNDETERMINED_STATUS
        predictions = self._assign_procedure_status(
            [row for row in rows if row.get("status") != ERROR_STATUS], undetermined_on_ambiguity=undetermined)
        if not errors:
            return {"predictions": predictions}
        # A missing run may be the one that started PCI: "diagnostic" is only provisional in an incomplete response.
        return {"predictions": predictions + errors, "incomplete": True, "error_count": len(errors)}

    @staticmethod
    def _bad_run(code: str, identity: tuple, error_entries: bool) -> dict:
        if not error_entries:
            raise RunError(code)
        return error_row(code, *identity)

    def _read_run(self, encoded: str) -> pydicom.Dataset:
        try:
            raw = base64.b64decode(encoded, validate=True)
            if not self._is_valid_dicom(raw):
                raise ValueError("Invalid DICOM")
            dicom = pydicom.dcmread(BytesIO(raw))
            if not str(dicom.SeriesInstanceUID) or not str(dicom.SOPInstanceUID):
                raise ValueError("Missing identity")
            return dicom
        except Exception as exc:
            if host_failure(exc):
                raise
            raise RunError("invalid_dicom") from exc

    def _prepare(self, dicom: pydicom.Dataset) -> torch.Tensor | RunError:
        """The clip of one run, or why it has none. Host failures (memory, disk, encoder) fail the request."""
        try:
            clip = self._process_dicom(dicom)
        except Exception as exc:
            if host_failure(exc):
                raise
            return RunError("unreadable_pixels")
        return RunError("not_multi_frame") if clip is None else clip

    def _process_dicom(self, dicom: pydicom.Dataset) -> torch.Tensor | None:
        """Full-frame 8-bit grayscale video -> (16,224,224) clip; None for a single image."""
        if int(getattr(dicom, "NumberOfFrames", 1) or 1) < 2:
            return None  # before decoding: a still is not a video, readable or not
        pixels = to_training_uint8(to_grayscale(decode_video(dicom)), getattr(dicom, "PhotometricInterpretation", None))
        return frames_to_clip(training_video_frames(pixels))

    def _extract_series_time(self, dicom: pydicom.Dataset) -> time | None:
        return self._extract_dicom_time(dicom, 'SeriesTime')

    @staticmethod
    def _extract_dicom_time(dicom: pydicom.Dataset, keyword: str) -> time | None:
        """A complete TM value (HHMMSS with optional fraction) of ``keyword``, else None."""
        raw: str | None = dicom.get(keyword)
        if not raw:
            return None
        raw = str(raw).strip()
        if not re.fullmatch(r"\d{6}(?:\.\d{1,6})?", raw):
            return None
        try:
            if '.' in raw:
                main_part, frac = raw.split('.')
                microseconds = int(frac.ljust(6, '0')[:6])
            else:
                main_part = raw
                microseconds = 0
            hours = int(main_part[:2])
            minutes = int(main_part[2:4])
            seconds = int(main_part[4:6])
            return time(hours, minutes, seconds, microseconds)
        except (ValueError, IndexError):
            return None

    def _run_inference(self, dicoms: List[pydicom.Dataset], dicom_names: List[str], error_entries: bool = False) -> list[dict]:
        """One row per video, in request order: its labels, or an error row (if requested) when it has none.

        `forward_batch_size` videos per GPU forward. Videos are prepared on `preprocess_workers` CPU threads, a
        window of whole batches at a time, so at most one window of prepared videos is held in memory. A model or
        GPU failure is not the fault of one run and fails the request.
        """
        if len(dicoms) != len(dicom_names):
            raise ValueError("Classifier identity count mismatch")
        results: list[dict | None] = [None] * len(dicoms)
        identities = []
        for dicom, dicom_name in zip(dicoms, dicom_names):
            series_uid = str(getattr(dicom, "SeriesInstanceUID", ""))
            sop_uid = str(getattr(dicom, "SOPInstanceUID", ""))
            if not series_uid or not sop_uid or series_uid != dicom_name:
                raise ValueError("Classifier input identity mismatch")
            identities.append((self._extract_series_time(dicom), series_uid, sop_uid))
        timed = [i for i, (series_time, _, _) in enumerate(identities) if series_time is not None]
        for i in sorted(set(range(len(dicoms))) - set(timed)):
            results[i] = self._bad_run("missing_series_time", identities[i], error_entries)
        config = CustomPredictionService.config
        size = max(1, int(getattr(config, "forward_batch_size", 1)))
        workers = max(1, int(getattr(config, "preprocess_workers", 1)))
        window = size * -(-workers // size)
        with torch.no_grad(), ThreadPoolExecutor(max_workers=workers) as pool:
            for start in range(0, len(timed), window):
                ready = []
                for i, clip in zip(timed[start:start + window], pool.map(self._prepare, [dicoms[i] for i in timed[start:start + window]])):
                    if isinstance(clip, RunError):
                        results[i] = self._bad_run(clip.code, identities[i], error_entries)
                    else:
                        ready.append((i, clip))
                for first in range(0, len(ready), size):
                    chunk = ready[first:first + size]
                    outputs = CustomPredictionService.models[MODEL_KEY](torch.stack([clip for _, clip in chunk]))
                    if any(values.shape[0] != len(chunk) for values in outputs.values()):
                        raise ValueError("Classifier returned a different number of predictions than videos")
                    for row, (i, _) in enumerate(chunk):
                        if all(np.isfinite(values[row]).all() for values in outputs.values()):
                            results[i] = self._result(outputs, row, identities[i], config.phase_rule)
                        else:
                            results[i] = self._bad_run("invalid_output", identities[i], error_entries)
        # Only now: a run in error must not decide which tag orders the runs that share its SeriesTime.
        good = [i for i in timed if results[i].get("status") != ERROR_STATUS]
        effective_times = chronology_times([
            (identities[i][0], self._extract_dicom_time(dicoms[i], 'AcquisitionTime'),
             self._extract_dicom_time(dicoms[i], 'ContentTime')) for i in good])
        for i, (effective, source) in zip(good, effective_times):
            if source != "SeriesTime":
                # Only for videos whose SeriesTime is shared: other predictions stay as before.
                results[i].update({"chronology_time": effective.isoformat(), "chronology_source": source})
        return results

    @staticmethod
    def _result(outputs: dict[str, np.ndarray], row: int, identity: tuple, phase_rule) -> dict:
        series_time, series_uid, sop_uid = identity
        result = video_labels(outputs, row, CustomPredictionService.class_mapping, phase_rule)
        result.update({
            "series_time": series_time.isoformat(),
            "dicom_name": series_uid,
            "series_instance_uid": series_uid,
            "sop_instance_uid": sop_uid,
        })
        return result
