import { graphql } from '@/gql';

export const CountRunsDocument = graphql(`
  query CountRuns(
    $appIDs: [UUID!]
    $environmentID: ID!
    $startTime: Time!
    $endTime: Time
    $status: [FunctionRunStatus!]
    $timeField: RunsOrderByField!
    $functionSlug: String
    $celQuery: String = null
    $isDeferred: Boolean = null
  ) {
    environment: workspace(id: $environmentID) {
      runs(
        filter: {
          appIDs: $appIDs
          from: $startTime
          until: $endTime
          status: $status
          timeField: $timeField
          fnSlug: $functionSlug
          query: $celQuery
          isDeferred: $isDeferred
        }
        orderBy: [{ field: $timeField, direction: DESC }]
      ) {
        totalCount
      }
    }
  }
`);

export const AppFilterDocument = graphql(`
  query AppFilter($envSlug: String!) {
    env: envBySlug(slug: $envSlug) {
      apps {
        externalID
        id
        name
      }
    }
  }
`);

export const FunctionRunFilterDocument = graphql(`
  query FunctionRunFilter($environmentID: ID!, $slug: String!) {
    workspace(id: $environmentID) {
      id
      workflow: workflowBySlug(slug: $slug) {
        id
        slug
        isPaused
        appExternalID
      }
    }
  }
`);
