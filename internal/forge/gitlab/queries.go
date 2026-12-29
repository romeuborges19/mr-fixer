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
    mergeRequests(sourceBranches: $sourceBranches, state: opened, first: 100) {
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
        sourceProject {
          fullPath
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
      notes(first: 100, after: $after, filter: ONLY_COMMENTS) {
        pageInfo {
          hasNextPage
          endCursor
        }
        nodes {
          id
          system
          createdAt
          updatedAt
          body
          author {
            username
          }
          maxAccessLevelOfAuthor
          position {
            newPath
            oldPath
            newLine
            oldLine
          }
          discussion {
            id
            resolved
          }
        }
      }
    }
  }
}
`
