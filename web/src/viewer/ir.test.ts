import { describe, expect, it } from 'vitest';

import { InvalidIRError, parsePreviewIR } from './ir';

function minimalIR(): Record<string, unknown> {
  return {
    schema: 'ysmcloset.preview/1',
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
    value.schema = 'ysmcloset.preview/2';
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

// ---------------------------------------------------------------------------
// 骨骼父子关系（这是浏览器侧校验器漏掉的一整类"会破坏渲染循环"的形状）
//
// 渲染器按 parentId 把骨骼挂到父节点上（scene.ts:418）。三类病态输入的后果：
//   - **悬空 parentId**：骨骼被静默挂到根，层级悄悄错了（模型姿势整体偏移，用户只会
//     看到"模型歪了"，没人会想到是 IR 错了）；
//   - **自引用 / 环**：three.js 的 `Object3D.add` 只挡"把自己加给自己"，挡不住 A→B→C→A，
//     于是 `updateMatrixWorld` 无递归终止条件 —— 浏览器里是 RangeError（栈溢出），
//     viewer 永远停在"加载中"。
//
// 服务端不会产出这种 IR（它自己建层级），但浏览器侧校验器的职责就是"不信任服务端"：
// 自建部署、老版本、反代篡改都在威胁模型里。
describe('骨骼父子关系校验', () => {
  const withSkeletons = (skeletons: unknown[]): Record<string, unknown> => {
    const ir = minimalIR();
    (ir.scene as Record<string, unknown>).skeletons = skeletons;
    // 网格挂到 root 上（root 必须存在，否则会先撞"未知骨骼"）。
    return ir;
  };

  it('拒绝悬空的 parentId', () => {
    const ir = withSkeletons([{ id: 'root', pivot: [0, 0, 0] }, { id: 'arm', parentId: 'nope', pivot: [0, 0, 0] }]);
    expect(() => parsePreviewIR(ir)).toThrow(/parentId|未知骨骼/);
  });

  it('拒绝自引用', () => {
    const ir = withSkeletons([{ id: 'root', pivot: [0, 0, 0], parentId: 'root' }]);
    expect(() => parsePreviewIR(ir)).toThrow(InvalidIRError);
  });

  it('拒绝二元环', () => {
    const ir = withSkeletons([
      { id: 'a', parentId: 'b', pivot: [0, 0, 0] },
      { id: 'b', parentId: 'a', pivot: [0, 0, 0] },
    ]);
    expect(() => parsePreviewIR(ir)).toThrow(/环|cycle/);
  });

  it('拒绝三元环', () => {
    const ir = withSkeletons([
      { id: 'a', parentId: 'c', pivot: [0, 0, 0] },
      { id: 'b', parentId: 'a', pivot: [0, 0, 0] },
      { id: 'c', parentId: 'b', pivot: [0, 0, 0] },
    ]);
    expect(() => parsePreviewIR(ir)).toThrow(InvalidIRError);
  });

  it('接受合法的深链（不误伤真模型）', () => {
    // 第一根必须叫 root：网格（fixture 里）挂在 root 上。
    const skeletons: Array<Record<string, unknown>> = [{ id: 'root', pivot: [0, 0, 0] }];
    for (let i = 1; i < 64; i += 1) {
      skeletons.push({ id: `b${i}`, parentId: i === 1 ? 'root' : `b${i - 1}`, pivot: [0, 0, 0] });
    }
    expect(() => parsePreviewIR(withSkeletons(skeletons))).not.toThrow();
  });
});

// 有限但巨大的数能通过 Number.isFinite，进 GPU 之后只能得到退化矩阵（模型塌成一点或
// 干脆不可见），用户看到的是"预览是空的"却没有任何提示。服务端 validator 有同一个上限
// （maxAbsNumber = 1e6），客户端镜像它——只为"不信任服务端"的自建场景兜底。
describe('数值范围与服务端同一口径', () => {
  it('拒绝超出 IR 范围的顶点坐标', () => {
    const ir = minimalIR();
    const mesh = (ir.scene as { meshes: Array<Record<string, unknown>> }).meshes[0];
    if (mesh === undefined) {
      throw new Error('fixture 缺 mesh');
    }
    mesh.positions = [1e7, 0, 0, 0, 1, 0, 0, 0, 1];
    expect(() => parsePreviewIR(ir)).toThrow(/有限数值|范围/);
  });

  it('拒绝超出范围的骨骼 pivot', () => {
    const ir = minimalIR();
    (ir.scene as Record<string, unknown>).skeletons = [{ id: 'root', pivot: [0, -1e7, 0] }];
    expect(() => parsePreviewIR(ir)).toThrow(InvalidIRError);
  });

  it('接受边界内的值（不误伤真模型）', () => {
    const ir = minimalIR();
    const mesh = (ir.scene as { meshes: Array<Record<string, unknown>> }).meshes[0];
    if (mesh === undefined) {
      throw new Error('fixture 缺 mesh');
    }
    mesh.positions = [1e6, 0, 0, 0, 1e6, 0, 0, 0, 1e6];
    expect(() => parsePreviewIR(ir)).not.toThrow();
  });
});
