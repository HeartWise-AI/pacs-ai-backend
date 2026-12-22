# Copyright (c) Meta Platforms, Inc. and affiliates.
#
# This source code is licensed under the MIT license found in ECHOJEPA_LICENSE next to this file.
"""EchoJEPA / V-JEPA ViT video encoder: only the inference path DeepCORO-JEPA ProcedureView v2 uses.

Vendored from the DeepCORO-JEPA v19 tree (source files and SHA-256 in data/weights_provenance.json):
``vision_transformer.py`` (vit_large), ``modules.py`` (Block, RoPEAttention, MLP) and ``patch_embed.py``
(PatchEmbed3D). Token masks, activation checkpointing, sin-cos positions, stochastic depth and the other
block types are training-time or unused options and are left out; module names are unchanged, so the
checkpoint loads strictly. Weight initialisation is left out because every tensor comes from the checkpoint.
"""

import torch
import torch.nn as nn
import torch.nn.functional as F


def rotate_queries_or_keys(x, pos):
    D = x.size(-1)

    # -- compute angle for each position
    omega = torch.arange(D // 2, dtype=x.dtype, device=x.device)
    omega /= D / 2.0
    omega = 1.0 / 10000**omega  # (D/2,)
    freq = torch.einsum("..., f -> ... f", pos, omega)  # (..., N, D/2), outer product

    # -- build rotation matrix and apply. The checkpoint was trained with this (non-interleaved) layout.
    emb_sin = freq.sin().squeeze(-1).repeat(1, 1, 1, 2)
    emb_cos = freq.cos().squeeze(-1).repeat(1, 1, 1, 2)

    y1, y2 = x.unflatten(-1, (-1, 2)).unbind(dim=-1)
    y = torch.stack((-y2, y1), dim=-1).flatten(-2)
    return (x * emb_cos) + (y * emb_sin)


class PatchEmbed3D(nn.Module):
    def __init__(self, patch_size=16, tubelet_size=2, in_chans=3, embed_dim=1024):
        super().__init__()
        kernel = (tubelet_size, patch_size, patch_size)
        self.proj = nn.Conv3d(in_chans, embed_dim, kernel_size=kernel, stride=kernel)

    def forward(self, x):
        return self.proj(x).flatten(2).transpose(1, 2)


class MLP(nn.Module):
    def __init__(self, in_features, hidden_features):
        super().__init__()
        self.fc1 = nn.Linear(in_features, hidden_features)
        self.act = nn.GELU()
        self.fc2 = nn.Linear(hidden_features, in_features)

    def forward(self, x):
        return self.fc2(self.act(self.fc1(x)))


class RoPEAttention(nn.Module):
    def __init__(self, dim, num_heads):
        super().__init__()
        self.num_heads = num_heads
        head_dim = dim // num_heads
        self.qkv = nn.Linear(dim, dim * 3, bias=True)
        self.proj = nn.Linear(dim, dim)
        self.axis_dim = int(2 * ((head_dim // 3) // 2))  # head channels rotated by each of depth, height, width

    def forward(self, x, T, H_patches, W_patches):
        B, N, C = x.size()
        qkv = self.qkv(x).unflatten(-1, (3, self.num_heads, -1)).permute(2, 0, 3, 1, 4)
        q, k, v = qkv[0], qkv[1], qkv[2]  # [B, num_heads, N, D]

        ids = torch.arange(int(T * H_patches * W_patches), device=x.device)
        tokens_per_frame = int(H_patches * W_patches)
        frame_ids = ids // tokens_per_frame
        height_ids = (ids - tokens_per_frame * frame_ids) // W_patches
        width_ids = (ids - tokens_per_frame * frame_ids) - W_patches * height_ids

        qs, ks, s = [], [], 0
        for pos in (frame_ids, height_ids, width_ids):
            qs.append(rotate_queries_or_keys(q[..., s : s + self.axis_dim], pos=pos))
            ks.append(rotate_queries_or_keys(k[..., s : s + self.axis_dim], pos=pos))
            s += self.axis_dim
        q = torch.cat([*qs, q[..., s:]], dim=-1)
        k = torch.cat([*ks, k[..., s:]], dim=-1)

        x = F.scaled_dot_product_attention(q, k, v)
        return self.proj(x.transpose(1, 2).reshape(B, N, C))


class Block(nn.Module):
    def __init__(self, dim, num_heads, mlp_ratio):
        super().__init__()
        self.norm1 = nn.LayerNorm(dim, eps=1e-6)
        self.attn = RoPEAttention(dim, num_heads)
        self.norm2 = nn.LayerNorm(dim, eps=1e-6)
        self.mlp = MLP(dim, int(dim * mlp_ratio))

    def forward(self, x, T, H_patches, W_patches):
        x = x + self.attn(self.norm1(x), T, H_patches, W_patches)
        return x + self.mlp(self.norm2(x))


class VisionTransformer(nn.Module):
    """ViT-L/16, tubelet 2, rotary positions: (B,3,T,H,W) -> (B, T/2 * H/16 * W/16, 1024)."""

    def __init__(self, patch_size=16, tubelet_size=2, embed_dim=1024, depth=24, num_heads=16, mlp_ratio=4):
        super().__init__()
        self.patch_size, self.tubelet_size = patch_size, tubelet_size
        self.patch_embed = PatchEmbed3D(patch_size, tubelet_size, 3, embed_dim)
        self.blocks = nn.ModuleList([Block(embed_dim, num_heads, mlp_ratio) for _ in range(depth)])
        self.norm = nn.LayerNorm(embed_dim, eps=1e-6)

    def forward(self, x):
        _, _, T, H, W = x.shape
        grid = (T // self.tubelet_size, H // self.patch_size, W // self.patch_size)
        x = self.patch_embed(x)
        for block in self.blocks:
            x = block(x, *grid)
        return self.norm(x)
