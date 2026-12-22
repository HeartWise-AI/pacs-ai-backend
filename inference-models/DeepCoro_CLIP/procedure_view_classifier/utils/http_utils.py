from typing import Any

from pydantic import BaseModel, Field, model_serializer
from fastapi.responses import JSONResponse

class PhaseRule(BaseModel):
    """Thresholds of utils/phase_rule.py, chosen on the validation split (unknown_rule_thresholds.json)."""

    not_coronary_threshold: float
    device_threshold_contrast: float
    device_threshold_no_contrast: float


class Config(BaseModel):
    class_mapping: str
    model_path: str
    phase_rule: PhaseRule
    # Videos per GPU forward and CPU threads preparing them. forward_batch_size is part of the preprocessing
    # contract and of the declared GPU memory: change the three together.
    forward_batch_size: int = Field(default=1, ge=1, le=16)
    preprocess_workers: int = Field(default=8, ge=1, le=16)


class HTTPResponse:
    def __init__(
        self,
        status: int,
        success: bool,
        message: str,
        data: Any | None = None,
        error_code: Any | None = None,
    ):
        self.status = status
        self.success = success
        self.message = message
        self.error_code = error_code
        self.data = data if data is not None else {}

    def _convert_to_dict(self, obj):
        if isinstance(obj, BaseModel):
            return obj.model_dump()  # Using model_dump() instead of dict()
        if isinstance(obj, dict):
            return {k: self._convert_to_dict(v) for k, v in obj.items()}
        if isinstance(obj, list):
            return [self._convert_to_dict(item) for item in obj]
        return obj

    def to_response(self) -> JSONResponse:
        response_data = {
            "success": self.success,
            "message": self.message,
            "data": self._convert_to_dict(self.data),
        }

        if self.error_code is not None:
            response_data["errorCode"] = self.error_code

        return JSONResponse(content=response_data, status_code=self.status)


class PredictRequest(BaseModel):
    seriesInstanceImages: dict[int, dict[int, str]] | None = None
    seriesInstanceMetadata: dict[str, Any] | None = None
    additionalMetadata: dict[str, Any] | None = None
    outputMode: str

class JsonPredictionResponse(BaseModel):
    # Labels as text, probabilities and angles as numbers; null only in the entry of a run in error.
    predictions: list[dict[str, str | int | float | dict[str, float] | None]]
    # Only in a response where some runs have no result, so a complete study keeps the 1.x shape.
    incomplete: bool | None = None
    error_count: int | None = None

    @model_serializer(mode="wrap")
    def _omit_when_complete(self, handler):
        data = handler(self)
        if self.incomplete is None:
            del data["incomplete"], data["error_count"]
        return data

class OHIFPredictionResponse(BaseModel):
    class Segmentation(BaseModel):
        labelmap: str
        dimensions: list[int]
        label: str
        segments: dict[str, int]

    segmentation: Segmentation
    measurements: list[Any] = Field(default_factory=list)


class HTMLPredictionResponse(BaseModel):
    htmlBase64: str = Field(
        ..., title="Base64 Encoded HTML", description="A base64 encoded HTML string."
    )


class WebAppPredictionResponse(BaseModel):
    webappPath: str = Field(
        ..., title="Web Application Path", description="The path to the web application viewer."
    )
    webappDataBase64: str = Field(
        ...,
        title="Base64 Encoded Webapp Data",
        description="Base64 encoded data for the web application.",
    )


class PDFPredictionResponse(BaseModel):
    pdfBase64: str = Field(
        ..., title="Base64 Encoded PDF", description="A base64 encoded string of the PDF."
    )
