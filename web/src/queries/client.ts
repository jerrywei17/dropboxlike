import { QueryClient } from '@tanstack/react-query'
import { ApiError, Code } from '@/api/client'

/** Errors retrying cannot fix. */
function permanent(err: unknown): boolean {
  return (
    err instanceof ApiError &&
    ([Code.InvalidArgument, Code.NotFound, Code.PermissionDenied, Code.FailedPrecondition, Code.Unauthenticated] as number[]).includes(
      err.code,
    )
  )
}

export const queryClient = new QueryClient({
  defaultOptions: {
    queries: {
      staleTime: 30_000,
      gcTime: 5 * 60_000,
      refetchOnWindowFocus: true,
      retry: (count, err) => !permanent(err) && count < 2,
    },
    mutations: { retry: false },
  },
})
