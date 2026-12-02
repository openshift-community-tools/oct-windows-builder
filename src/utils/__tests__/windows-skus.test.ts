import { describe, expect, it } from 'vitest';
import { TemplateKind } from '../k8s-resources';
import { groupWindowsFamilies, preferredTemplateRef, templateRefOf, templatesInNamespace } from '../windows-skus';

const tpl = (namespace: string, name: string): TemplateKind =>
  ({
    apiVersion: 'template.openshift.io/v1',
    kind: 'Template',
    metadata: {
      namespace,
      name,
      labels: { 'template.kubevirt.io/type': 'base', 'os.template.kubevirt.io/win2k22': 'true' },
    },
    parameters: [{ name: 'DATA_SOURCE_NAME', value: 'win2k22' }],
    objects: [],
  }) as unknown as TemplateKind;

describe('templatesInNamespace', () => {
  // The builder may only update Templates in its template namespace (its Roles):
  // the picker must not offer the copy in another project.
  const all = [tpl('openshift', 'windows2k22-server-medium'), tpl('team-templates', 'windows2k22-server-medium'), tpl('openshift', 'windows2k22-server-large')];

  it("keeps only the builder's template namespace", () => {
    expect(templatesInNamespace(all, 'openshift').map(templateRefOf)).toEqual([
      'openshift/windows2k22-server-medium',
      'openshift/windows2k22-server-large',
    ]);
    expect(templatesInNamespace(all, 'team-templates').map(templateRefOf)).toEqual(['team-templates/windows2k22-server-medium']);
  });

  it('offers nothing until the namespace is known', () => {
    expect(templatesInNamespace(all, undefined)).toEqual([]);
    expect(templatesInNamespace(all, '')).toEqual([]);
  });

  it('picks the preferred template among the allowed ones only', () => {
    const family = groupWindowsFamilies(all).find((f) => f.id === 'win2k22');
    expect(family?.templates).toHaveLength(3);
    expect(preferredTemplateRef(templatesInNamespace(family?.templates || [], 'openshift'))).toBe('openshift/windows2k22-server-medium');
  });
});
