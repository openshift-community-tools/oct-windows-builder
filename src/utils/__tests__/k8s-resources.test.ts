import { describe, expect, it } from 'vitest';
import { listInNamespace } from '../k8s-resources';

const TPL = { group: 'template.openshift.io', version: 'v1', kind: 'Template' };

describe('listInNamespace', () => {
  // The page watches Templates, DataVolumes and DataSources only in the namespaces
  // the builder reports: a user who may list Templates only there gets a picker.
  it('watches only the given namespace', () => {
    expect(listInNamespace(TPL, 'openshift', true)).toEqual({ groupVersionKind: TPL, isList: true, namespaced: true, namespace: 'openshift' });
  });
  it('watches nothing, never the whole cluster, until the namespace is known', () => {
    expect(listInNamespace(TPL, undefined, true)).toBeNull();
    expect(listInNamespace(TPL, '', true)).toBeNull();
  });
  it('watches nothing when the kind is not served', () => {
    expect(listInNamespace(TPL, 'openshift', false)).toBeNull();
  });
});
