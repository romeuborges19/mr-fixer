package gitlab

const currentUserQuery = `
query {
  currentUser {
    username
  }
}
`

const findOpenMRQuery = `
query($projectPath: ID!, $sourceBranches: [String!]) {
  currentUser {
    username
  }
  project(fullPath: $projectPath) {
    mergeRequests(sourceBranches: $sourceBranches, state: opened, first: 10) {
      nodes {
        iid
        title
        webUrl
        state
        sourceBranch
        targetBranch
        diffHeadSha
        author {
          username
        }
      }
    }
  }
}
`

const reviewSnapshotQuery = `
query($projectPath: ID!, $iid: String!, $after: String) {
  currentUser {
    username
  }
  project(fullPath: $projectPath) {
    mergeRequest(iid: $iid) {
      iid
      title
      webUrl
      state
      sourceBranch
      targetBranch
      diffHeadSha
      author {
        username
      }
      reviewers {
        nodes {
          username
          mergeRequestInteraction {
            reviewState
          }
        }
      }
      discussions(first: 100, after: $after) {
        pageInfo {
          hasNextPage
          endCursor
        }
        nodes {
          id
          resolved
          resolvable
          notes(first: 100) {
            nodes {
              id
              system
              createdAt
              updatedAt
              body
              author {
                username
              }
              position {
                newPath
                oldPath
                newLine
                oldLine
                positionType
              }
            }
          }
        }
      }
    }
  }
}
`
