/**
 * Components as the pages read them.
 *
 * The pages read `labels` and `extraIdentity` without asking whether they are there. The service
 * writes both in every descriptor, empty ones included, as odg-core did. What it answers without
 * `labels` are the entries of the dependencies route that only name a component version
 * (`populate=componentReferences`, and component versions that could not be read): they carry a
 * name, a version and where they come from, in odg-core too. The defaults below are for those,
 * and keep a page from failing on a descriptor member a service leaves out.
 *
 * This module has no dependency so it runs under `node --test`.
 */


const withArtefactDefaults = (artefact) => {
  return {
    ...artefact,
    labels: artefact.labels ?? [],
    extraIdentity: artefact.extraIdentity ?? {},
  }
}


/**
 * The component (the `component` member of a descriptor, or an entry of the dependencies of a
 * component) with `labels` and `extraIdentity` wherever a page reads them. Lists the component
 * does not have (an entry that only references a component has no resources) are not added.
 */
export const withDescriptorDefaults = (component) => {
  if (!component) return component

  return {
    ...component,
    labels: component.labels ?? [],
    ...(component.resources && {resources: component.resources.map(withArtefactDefaults)}),
    ...(component.sources && {sources: component.sources.map(withArtefactDefaults)}),
    ...(component.componentReferences && {
      componentReferences: component.componentReferences.map(withArtefactDefaults),
    }),
  }
}
