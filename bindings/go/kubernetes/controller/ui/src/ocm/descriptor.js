/**
 * Components as the pages read them.
 *
 * odg-core serialised every member of a component descriptor, empty ones included; the service
 * leaves out `labels` and `extraIdentity` where they are empty, as the component descriptor
 * format allows. The pages read both without asking whether they are there.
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
