import { describe, expect, it } from 'vitest';

import {
  EULER_ORDER,
  MODEL_UNITS_PER_DISPLAY_UNIT,
  applyUvMirror,
  composeBoneMatrix,
  computeBounds,
  computeFitView,
  eulerZYXToQuaternion,
  mirrorU,
  modelToDisplay,
  multiplyMat4,
  quatRotate,
  sampleKeyframes,
  transformPoint,
} from './math';

const close = (actual: number, expected: number) => expect(actual).toBeCloseTo(expected, 10);
const closeVec = (actual: readonly number[] | null, expected: readonly number[]) => {
  expect(actual).not.toBeNull();
  if (!actual) return;
  expect(actual).toHaveLength(expected.length);
  expected.forEach((value, index) => close(actual[index] as number, value));
};

describe('model units (16 model units = 1 display unit)', () => {
  it('converts model-space vectors into display space', () => {
    expect(MODEL_UNITS_PER_DISPLAY_UNIT).toBe(16);
    closeVec(modelToDisplay([16, 32, -16]), [1, 2, -1]);
    closeVec(modelToDisplay([0, 0, 0]), [0, 0, 0]);
    closeVec(modelToDisplay([4, -8, 24]), [0.25, -0.5, 1.5]);
  });
});

describe('euler order', () => {
  it('is ZYX intrinsic (X applied first, then Y, then Z)', () => {
    expect(EULER_ORDER).toBe('ZYX');
  });

  it('rotates X by 90deg before Y (ZYX), not after', () => {
    // R = Rz * Ry * Rx applied to the +Z axis with x=90deg, y=90deg:
    // Rx turns +Z into -Y, then Ry leaves -Y unchanged -> (0,-1,0).
    const q = eulerZYXToQuaternion([Math.PI / 2, Math.PI / 2, 0]);
    closeVec(quatRotate(q, [0, 0, 1]), [0, -1, 0]);
  });

  it('matches a hand-computed 90deg Z rotation', () => {
    const q = eulerZYXToQuaternion([0, 0, Math.PI / 2]);
    closeVec(quatRotate(q, [1, 0, 0]), [0, 1, 0]);
    closeVec(quatRotate(q, [0, 1, 0]), [-1, 0, 0]);
  });

  it('treats a zero rotation as identity', () => {
    const q = eulerZYXToQuaternion([0, 0, 0]);
    closeVec(q, [0, 0, 0, 1]);
  });
});

describe('pivot / bind pose transform', () => {
  it('translates by pivot plus bind-pose position in display units', () => {
    const matrix = composeBoneMatrix([16, 32, 0], { position: [0, 16, 0] });
    closeVec(transformPoint(matrix, [0, 0, 0]), [1, 3, 0]);
  });

  it('applies scale before rotation around the bone pivot origin', () => {
    const matrix = composeBoneMatrix([16, 0, 0], {
      rotation: [0, 0, Math.PI / 2],
      scale: [1, 1, 1],
    });
    // Geometry lives in display units around the pivot origin.
    closeVec(transformPoint(matrix, [1, 0, 0]), [1, 1, 0]);

    const scaled = composeBoneMatrix([0, 0, 0], {
      rotation: [0, 0, Math.PI / 2],
      scale: [2, 2, 2],
    });
    closeVec(transformPoint(scaled, [1, 0, 0]), [0, 2, 0]);
  });

  it('composes child transforms as parent * child', () => {
    const parent = composeBoneMatrix([16, 0, 0], {});
    const child = composeBoneMatrix([0, 16, 0], {});
    const world = multiplyMat4(parent, child);
    closeVec(transformPoint(world, [0, 0, 0]), [1, 1, 0]);
  });
});

describe('UV mirroring', () => {
  it('mirrors U only and leaves V untouched', () => {
    close(mirrorU(0), 1);
    close(mirrorU(0.25), 0.75);
    close(mirrorU(1), 0);
    expect(applyUvMirror([0.25, 0.8], false)).toEqual([0.25, 0.8]);
    expect(applyUvMirror([0.25, 0.8], true)).toEqual([0.75, 0.8]);
  });

  it('is an involution: mirroring twice restores the original UVs', () => {
    const uvs = [0.1, 0.2, 0.3, 0.4, 0.9, 1];
    closeVec(applyUvMirror(applyUvMirror(uvs, true), true), uvs);
  });
});

describe('automatic framing', () => {
  it('computes bounds, center, size and radius', () => {
    const bounds = computeBounds([-16, -32, 0, 16, 32, 16]);
    closeVec(bounds.min, [-16, -32, 0]);
    closeVec(bounds.max, [16, 32, 16]);
    closeVec(bounds.center, [0, 0, 8]);
    closeVec(bounds.size, [32, 64, 16]);
    close(bounds.radius, Math.sqrt(16 * 16 + 32 * 32 + 8 * 8));
  });

  it('places the camera so the bounding sphere fits the narrower FOV', () => {
    const bounds = computeBounds([-1, -1, -1, 1, 1, 1]);
    const view = computeFitView(bounds, { fovYRad: Math.PI / 3, aspect: 16 / 9 });
    expect(view.distance).toBeGreaterThan(0);
    closeVec(view.target, [0, 0, 0]);
    expect(view.far).toBeGreaterThan(view.near);

    const halfFovY = Math.PI / 6;
    const halfFovX = Math.atan(Math.tan(halfFovY) * (16 / 9));
    const limiting = Math.min(halfFovY, halfFovX);
    expect(bounds.radius / view.distance).toBeLessThanOrEqual(Math.sin(limiting) + 1e-9);
  });

  it('needs more distance for a narrower FOV and honours margin', () => {
    const bounds = computeBounds([-1, -1, -1, 1, 1, 1]);
    const wide = computeFitView(bounds, { fovYRad: Math.PI / 2, aspect: 1 });
    const narrow = computeFitView(bounds, { fovYRad: Math.PI / 8, aspect: 1 });
    expect(narrow.distance).toBeGreaterThan(wide.distance);

    const margined = computeFitView(bounds, { fovYRad: Math.PI / 2, aspect: 1, margin: 1.5 });
    close(margined.distance, wide.distance * (1.5 / 1.15));
  });
});

describe('keyframe sampling', () => {
  const keys = [
    { t: 1, v: [0, 0, 0] as const, curve: 'linear' as const },
    { t: 3, v: [2, 4, 6] as const, curve: 'linear' as const },
  ];

  it('interpolates linearly between keys', () => {
    closeVec(sampleKeyframes(keys, 2), [1, 2, 3]);
  });

  it('clamps before the first and after the last key', () => {
    closeVec(sampleKeyframes(keys, 0), [0, 0, 0]);
    closeVec(sampleKeyframes(keys, 99), [2, 4, 6]);
  });

  it('holds the previous value for step curves', () => {
    const stepKeys = [
      { t: 0, v: [0, 0, 0] as const, curve: 'step' as const },
      { t: 2, v: [5, 0, 0] as const, curve: 'step' as const },
    ];
    closeVec(sampleKeyframes(stepKeys, 1.9), [0, 0, 0]);
    closeVec(sampleKeyframes(stepKeys, 2), [5, 0, 0]);
  });
});
