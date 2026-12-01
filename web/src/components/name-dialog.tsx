import { useState, type FormEvent } from 'react'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { nameError } from '@/lib/paths'

/** Asks for one file or folder name (new folder, rename). */
export function NameDialog({
  open,
  onOpenChange,
  title,
  description,
  initial = '',
  submitLabel,
  onSubmit,
}: {
  open: boolean
  onOpenChange: (o: boolean) => void
  title: string
  description?: string
  initial?: string
  submitLabel: string
  onSubmit: (name: string) => Promise<unknown>
}) {
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-md">
        {open && (
          <NameForm
            title={title}
            description={description}
            initial={initial}
            submitLabel={submitLabel}
            onCancel={() => onOpenChange(false)}
            onSubmit={async (name) => {
              await onSubmit(name)
              onOpenChange(false)
            }}
          />
        )}
      </DialogContent>
    </Dialog>
  )
}

function NameForm({
  title,
  description,
  initial,
  submitLabel,
  onCancel,
  onSubmit,
}: {
  title: string
  description?: string
  initial: string
  submitLabel: string
  onCancel: () => void
  onSubmit: (name: string) => Promise<void>
}) {
  const [name, setName] = useState(initial)
  const [busy, setBusy] = useState(false)
  const error = name === '' ? null : nameError(name)

  async function submit(e: FormEvent) {
    e.preventDefault()
    if (nameError(name)) return
    setBusy(true)
    try {
      await onSubmit(name.trim().normalize('NFC'))
    } catch {
      // reported by the mutation
    } finally {
      setBusy(false)
    }
  }

  return (
    <form onSubmit={submit} className="grid gap-4">
      <DialogHeader>
        <DialogTitle>{title}</DialogTitle>
        {description && <DialogDescription>{description}</DialogDescription>}
      </DialogHeader>
      <div className="grid gap-2">
        <Label htmlFor="item-name">名稱</Label>
        <Input
          id="item-name"
          value={name}
          onChange={(e) => setName(e.target.value)}
          autoFocus
          onFocus={(e) => {
            // Select the name without its extension, like file managers do.
            const dot = initial.lastIndexOf('.')
            e.currentTarget.setSelectionRange(0, dot > 0 ? dot : initial.length)
          }}
          aria-invalid={!!error}
        />
        {error && <p className="text-sm text-destructive">{error}</p>}
      </div>
      <DialogFooter>
        <Button type="button" variant="outline" onClick={onCancel}>
          取消
        </Button>
        <Button type="submit" disabled={busy || !!nameError(name) || name.trim() === initial}>
          {submitLabel}
        </Button>
      </DialogFooter>
    </form>
  )
}
