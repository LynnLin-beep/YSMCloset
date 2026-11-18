import { describe, expect, it } from 'vitest';

import { InvalidIRError, parsePreviewIR } from './ir';

function minimalIR(): Record<string, unknown> {
  return {
    schema: 'ymm.preview/1',
    modelId: 'm1',
    revisionId: 'r1',
    scene: {
      skeletons: [{ id: 'root', pivot: [0, 0, 0] }],
      meshes: [
        {
          id: 'mesh1',
          skeletonId: 'root',
          materialId: 'mat1',
          positions: [0, 0, 0, 16, 0, 0, 0, 16, 0],
          uvs: [0, 0, 1, 0, 0, 1],
          triangles: [0, 1, 2],
        },
      ],
      materials: [{ id: 'mat1', resourceId: 'tex1', alphaMode: 'opaque' }],
    },
    resources: [{ id: 'tex1', mediaType: 'image/png', size: 1024 }],
    clips: [
      {
        id: 'idle',
        durationSec: 1,
        loop: 'loop',
        tracks: [
          {
            boneId: 'root',
            position: [],
            rotation: [{ t: 0, v: [0, 0, 0] }],
            scale: [],
          },
        ],
        events: [],
      },
    ],
    roulette: {
      rootId: 'root-menu',
      menus: [
        {
          id: 'root-menu',
          items: [{ label: '挥手', action: { kind: 'play', clipId: 'idle' } }],
        },
      ],
    },
    warnings: [],
  };
}

describe('parsePreviewIR (browser-side validation)', () => {
  it('accepts a well-formed ModelIR v1', () => {
    const ir = parsePreviewIR(minimalIR());
    expect(ir.modelId).toBe('m1');
    expect(ir.scene.skeletons[0]?.id).toBe('root');
  });

  it('rejects an unknown schema before rendering anything', () => {
    const value = minimalIR();
    value.schema = 'ymm.preview/2';
    expect(() => parsePreviewIR(value)).toThrow(InvalidIRError);
  });

  it('rejects duplicate skeleton ids and meshes bound to unknown bones', () => {
    const duplicate = minimalIR();
    (duplicate.scene as { skeletons: unknown[] }).skeletons.push({ id: 'root', pivot: [0, 0, 0] });
    expect(() => parsePreviewIR(duplicate)).toThrow(/骨骼 ID 重复/);

    const orphan = minimalIR();
    (orphan.scene as { meshes: Array<Record<string, unknown>> }).meshes[0]!.skeletonId = 'gone';
    expect(() => parsePreviewIR(orphan)).toThrow(/未知骨骼/);
  });

  it('rejects geometry whose indices or UVs would break the render loop', () => {
    const badIndex = minimalIR();
    (badIndex.scene as { meshes: Array<Record<string, unknown>> }).meshes[0]!.triangles = [0, 1, 9];
    expect(() => parsePreviewIR(badIndex)).toThrow(/索引越界/);

    const badUv = minimalIR();
    (badUv.scene as { meshes: Array<Record<string, unknown>> }).meshes[0]!.uvs = [0, 0];
    expect(() => parsePreviewIR(badUv)).toThrow(/UV/);
  });

  it('rejects unsupported texture media types even if the IR claims them', () => {
    const value = minimalIR();
    (value.resources as Array<Record<string, unknown>>)[0]!.mediaType = 'image/svg+xml';
    expect(() => parsePreviewIR(value)).toThrow(/mediaType/);
  });

  it('rejects material references to unknown resources', () => {
    const value = minimalIR();
    (value.scene as { materials: Array<Record<string, unknown>> }).materials[0]!.resourceId = 'missing';
    expect(() => parsePreviewIR(value)).toThrow(/未知资源/);
  });

  it('rejects malformed clips and tracks before the animation loop sees them', () => {
    const badTrack = minimalIR();
    (badTrack.clips as Array<Record<string, unknown>>)[0]!.tracks = [{ boneId: 'gone', position: [], rotation: [], scale: [] }];
    expect(() => parsePreviewIR(badTrack)).toThrow(/未知骨骼/);

    const badKeys = minimalIR();
    (badKeys.clips as Array<Record<string, unknown>>)[0]!.tracks = [
      { boneId: 'root', position: [], rotation: [{ t: -1, v: [0, 0, 0] }], scale: [] },
    ];
    expect(() => parsePreviewIR(badKeys)).toThrow(/关键帧/);

    const badLoop = minimalIR();
    (badLoop.clips as Array<Record<string, unknown>>)[0]!.loop = 'pingpong';
    expect(() => parsePreviewIR(badLoop)).toThrow(/loop/);
  });

  it('rejects roulette actions outside play/submenu/back/setting/unsupported', () => {
    const value = minimalIR();
    (value.roulette as { menus: Array<{ items: unknown[] }> }).menus[0]!.items = [
      { label: '坏动作', action: { kind: 'launch', url: 'https://example.invalid/x' } },
    ];
    expect(() => parsePreviewIR(value)).toThrow(/动作/);
  });
});
