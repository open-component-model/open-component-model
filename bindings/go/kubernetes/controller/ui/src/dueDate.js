/**
 * Due dates as the pages show them.
 *
 * Upstream shows the sprint a finding is due in: odg-core answers a rescoring proposal with its
 * `sprint` (`{name, end_date}`), and the pages build the "Due Date" column, its filter and its order
 * from that. This service has no sprints. It answers a proposal with the day its finding is due
 * (`due_date`) and `sprint: null`, which the pages show as "No date found, please check the sprints
 * configuration" although the day is known.
 *
 * A proposal that is due on a day is therefore given that day as its sprint. The day ends in the
 * time zone of the reader, as the days of the sprints do.
 *
 * This module has no dependency so it runs under `node --test`.
 */


/**
 * The proposal with the day it is due as its sprint, when it has a due date and no sprint. `isDueDate`
 * tells the pages that the name of the sprint is a day and not the name of a sprint.
 */
export const withDueDate = (proposal) => {
  if (!proposal || proposal.sprint || !proposal.due_date) return proposal

  return {
    ...proposal,
    sprint: {
      name: proposal.due_date,
      end_date: `${proposal.due_date}T00:00:00`,
      isDueDate: true,
    },
  }
}
