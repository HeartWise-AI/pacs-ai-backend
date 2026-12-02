import sys
import os
import struct
import torch
import numpy as np
from PIL import Image
from torchvision import transforms
from pydicom.encaps import get_frame
from pydicom.pixels import pixel_array
from pydicom.uid import (
    JPEG2000TransferSyntaxes,
    JPEGLSTransferSyntaxes,
    JPEGTransferSyntaxes,
    RLELossless,
)

# --- IMPORTS BRAINGPT ---
otter_parent_path = "/app/otter"
flamingo_parent_path = "/app/otter/flamingo"

if otter_parent_path not in sys.path:
    sys.path.append(otter_parent_path)
if flamingo_parent_path not in sys.path:
    sys.path.append(flamingo_parent_path)

from otter.modeling_otter import OtterForConditionalGeneration

NUM_SLICES = 24
MAX_ROWS = 1024
MAX_COLUMNS = 1024
MAX_SLICES = 2048

# Non-hierarchical JPEG SOF markers and the JPEG-LS SOF55 marker.
_JPEG_FRAME_MARKERS = {0xC0, 0xC1, 0xC2, 0xC3, 0xC9, 0xCA, 0xCB, 0xF7}
# Segments allowed before the frame header: DHT, DAC, DQT, DRI, APPn, LSE, COM.
_JPEG_TABLE_MARKERS = {0xC4, 0xCC, 0xDB, 0xDD, *range(0xE0, 0xF0), 0xF8, 0xFE}


def _slice_count(ds) -> int:
    """Validate the header of one instance and return how many slices it holds."""
    rows, columns = ds.get("Rows"), ds.get("Columns")
    if not isinstance(rows, int) or not isinstance(columns, int):
        raise ValueError("DICOM instance has no valid Rows/Columns.")
    if not (0 < rows <= MAX_ROWS and 0 < columns <= MAX_COLUMNS):
        raise ValueError(
            f"DICOM matrix {rows}x{columns} exceeds the {MAX_ROWS}x{MAX_COLUMNS} limit."
        )
    if ds.get("SamplesPerPixel", 1) != 1:
        raise ValueError("Only single-sample (grayscale) CT slices are supported.")
    if "ExtendedOffsetTable" in ds:
        raise ValueError("DICOM instances with an Extended Offset Table are not supported.")
    frames = int(ds.get("NumberOfFrames") or 1)
    if not 0 < frames <= MAX_SLICES:
        raise ValueError(f"DICOM instance declares {frames} frames; the limit is {MAX_SLICES}.")
    return frames


def _jpeg_frame_size(frame: bytes):
    if frame[:2] != b"\xff\xd8":
        return None
    offset = 2
    while offset + 10 <= len(frame) and frame[offset] == 0xFF:
        marker = frame[offset + 1]
        if marker in _JPEG_FRAME_MARKERS:
            rows, columns = struct.unpack(">HH", frame[offset + 5 : offset + 9])
            return rows, columns, frame[offset + 9]
        if marker not in _JPEG_TABLE_MARKERS:
            return None
        offset += 2 + struct.unpack(">H", frame[offset + 2 : offset + 4])[0]
    return None


def _j2k_frame_size(frame: bytes):
    if frame[:4] != b"\xff\x4f\xff\x51" or len(frame) < 42:
        return None
    xsiz, ysiz, xosiz, yosiz = struct.unpack(">IIII", frame[8:24])
    return ysiz - yosiz, xsiz - xosiz, struct.unpack(">H", frame[40:42])[0]


def _check_encoded_frame(ds, index: int, frames: int) -> None:
    """Refuse a compressed frame whose codestream would decode to more than its header declares.

    Decoders size their output from the codestream, not from Rows/Columns, so the
    header caps alone do not bound the allocation for encapsulated pixel data.
    """
    transfer_syntax = ds.file_meta.TransferSyntaxUID
    if not transfer_syntax.is_encapsulated:
        return
    frame = get_frame(ds.PixelData, index, number_of_frames=frames)
    native_bytes = ds.Rows * ds.Columns * ((ds.BitsAllocated + 7) // 8)
    if len(frame) > 2 * native_bytes + 1024:
        raise ValueError("Compressed DICOM frame is larger than its declared matrix allows.")
    if transfer_syntax == RLELossless:
        return
    if transfer_syntax in JPEG2000TransferSyntaxes:
        size = _j2k_frame_size(frame)
    elif transfer_syntax in JPEGTransferSyntaxes or transfer_syntax in JPEGLSTransferSyntaxes:
        size = _jpeg_frame_size(frame)
    else:
        raise ValueError(f"Unsupported DICOM transfer syntax {transfer_syntax}.")
    if size != (ds.Rows, ds.Columns, 1):
        raise ValueError("Compressed DICOM frame does not match its declared matrix.")


class BrainGPTInference:
    def __init__(self):
        self.model = None
        self.device = torch.device("cuda" if torch.cuda.is_available() else "cpu")
        self.tokenizer = None
        self.transform_pipeline = None
        
        
    def load_model(self):
        """Charge le modèle une seule fois en mémoire."""
        if self.model is not None:
            return # Déjà chargé

        print("--- LOADING BRAINGPT MODEL (31GB) ---")
        script_dir = os.path.dirname(os.path.abspath(__file__))
        model_path = os.path.join(script_dir, "models", "OTTER_CLIP_BRAINGPT_hf")
        
        self.model = OtterForConditionalGeneration.from_pretrained(
            model_path, local_files_only=True
        )
        self.model.to(self.device)
        self.model.eval()
        
        self.tokenizer = self.model.text_tokenizer
        
        # Pipeline de transformation d'image
        FLAMINGO_MEAN = [0.481, 0.458, 0.408]
        FLAMINGO_STD = [0.269, 0.261, 0.276]
        self.transform_pipeline = transforms.Compose([
            transforms.Resize((224, 224), interpolation=transforms.InterpolationMode.BICUBIC),
            transforms.ToTensor(),
            transforms.Normalize(mean=FLAMINGO_MEAN, std=FLAMINGO_STD),
        ])
        print("--- BRAINGPT READY ---")

    def _slice_tensor(self, ds, frame: int, frames: int):
        _check_encoded_frame(ds, frame, frames)
        slice_2d = pixel_array(ds, index=frame).astype(float)
        if np.ptp(slice_2d) == 0:
            slice_norm = slice_2d
        else:
            slice_norm = 255 * (slice_2d - np.min(slice_2d)) / (np.ptp(slice_2d) + 1e-8)

        slice_uint8 = slice_norm.astype(np.uint8)
        img_pil = Image.fromarray(slice_uint8).convert("RGB")
        return self.transform_pipeline(img_pil)

    def predict(self, dicom_list: list):
        """Réalise une inférence sur les images DICOM dans le dossier input_dir."""
        if not dicom_list:
            return "Erreur: Liste DICOM vide."
        
        dicom_list.sort(key=lambda x: float(x.InstanceNumber) if hasattr(x, 'InstanceNumber') else 0)

        # Validate every header before decoding any pixel data.
        frame_counts = [_slice_count(ds) for ds in dicom_list]
        total_slices = sum(frame_counts)
        if total_slices > MAX_SLICES:
            raise ValueError(f"Study holds {total_slices} slices; the limit is {MAX_SLICES}.")
        slices = [
            (ds, frame, frames)
            for ds, frames in zip(dicom_list, frame_counts, strict=True)
            for frame in range(frames)
        ]

        # 2. Sélection 24 slices
        indices = np.linspace(0, total_slices - 1, NUM_SLICES).astype(int)

        tensors_by_index = {}
        processed_slices_tensors = []
        for idx in indices:
            if idx not in tensors_by_index:
                tensors_by_index[idx] = self._slice_tensor(*slices[idx])
            processed_slices_tensors.append(tensors_by_index[idx])

        # 3. Inférence
        volume_tensor = torch.stack(processed_slices_tensors)
        volume_tensor = volume_tensor.unsqueeze(0).unsqueeze(1)
        
        vision_x = volume_tensor.to(self.device, dtype=self.model.dtype)
        
        #instruction = "You are provided with brain CT slices from a single study. The number of slices is 24. Please generate medical descriptions based on the images in a consistent style."
        instruction = (" You are provided with brain CT slices from a single study. "
                        "The number of slices is 24. "
                        "Please generate medical descriptions based on the images in a consistent style. "
                        "Use the following guidelines: - Degree: Indicate the intensity or state (e.g., normal, mild, chronic, old, etc). "
                        "- Landmark: Specify the area of interest (e.g., intracerebral, midline, parenchyma, sulci, etc). "
                        "- Feature: Describe any observed abnormalities (e.g., hemorrhage, atrophy, infarcts, etc). "
                        "- Impression: Conclude with a clinical impression (e.g., arteriosclerotic encephalopathy, intracerebral hemorrhage, dementia, etc). "
                        "Ensure consistency and clarity in the report.")
                            
        
        prompt = f"<image>User: {instruction} GPT:<answer>"
       
        
        lang_x = self.tokenizer([prompt], return_tensors="pt")
        lang_x_input_ids = lang_x["input_ids"].to(self.device)
        lang_x_attention_mask = lang_x["attention_mask"].to(self.device)

        with torch.no_grad():
            generated_ids = self.model.generate(
                vision_x=vision_x,
                lang_x=lang_x_input_ids,
                attention_mask=lang_x_attention_mask,
                max_new_tokens=512
            )

        output_text = self.tokenizer.decode(generated_ids[0])
        if "<answer>" in output_text:
            output_text = output_text.split("<answer>")[-1]
        output_text = output_text.replace("<|endofchunk|>", "").strip().strip('"')
        
        return output_text