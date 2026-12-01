import { Link } from '@tanstack/react-router'
import { Fragment } from 'react'
import {
  Breadcrumb,
  BreadcrumbItem,
  BreadcrumbLink,
  BreadcrumbList,
  BreadcrumbPage,
  BreadcrumbSeparator,
} from '@/components/ui/breadcrumb'
import { segments } from '@/lib/paths'

export function FileBreadcrumbs({ displayPath }: { displayPath: string }) {
  const parts = segments(displayPath)
  return (
    <Breadcrumb>
      <BreadcrumbList className="text-base">
        <BreadcrumbItem>
          {parts.length === 0 ? (
            <BreadcrumbPage className="text-xl font-semibold tracking-tight">我的檔案</BreadcrumbPage>
          ) : (
            <BreadcrumbLink asChild>
              <Link to="/files/$" params={{ _splat: '' }}>
                我的檔案
              </Link>
            </BreadcrumbLink>
          )}
        </BreadcrumbItem>
        {parts.map((name, i) => (
          <Fragment key={i}>
            <BreadcrumbSeparator />
            <BreadcrumbItem className="min-w-0">
              {i === parts.length - 1 ? (
                <BreadcrumbPage className="truncate text-xl font-semibold tracking-tight">{name}</BreadcrumbPage>
              ) : (
                <BreadcrumbLink asChild className="max-w-48 truncate">
                  <Link to="/files/$" params={{ _splat: parts.slice(0, i + 1).join('/') }}>
                    {name}
                  </Link>
                </BreadcrumbLink>
              )}
            </BreadcrumbItem>
          </Fragment>
        ))}
      </BreadcrumbList>
    </Breadcrumb>
  )
}
