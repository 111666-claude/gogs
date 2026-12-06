import { useMutation } from "@tanstack/react-query";
import { Link, useRouter } from "@tanstack/react-router";
import { CircleCheck, CircleDot, Plus, TriangleAlert, X } from "lucide-react";
import { type FormEvent, useState } from "react";
import { useTranslation } from "react-i18next";

import { SidebarSection } from "@/components/IssueForm";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import {
  type IssueDependency,
  type IssueRef,
  type RepoIssueData,
  addRepoIssueBlocker,
  removeRepoIssueBlocker,
} from "@/lib/queries/repo";
import { FormError } from "@/lib/queries/request";
import { toastError } from "@/lib/toast-error";
import { cn } from "@/lib/utils";

// parseIssueNumber reads a typed issue number, accepting "12" or "#12".
function parseIssueNumber(value: string): number | null {
  const trimmed = value.trim().replace(/^#/, "");
  if (!/^\d+$/.test(trimmed)) {
    return null;
  }
  const index = Number(trimmed);
  return Number.isSafeInteger(index) && index > 0 ? index : null;
}

// DependencyLink links a related issue of the same repository.
function DependencyLink({ issueRef, dependency }: { issueRef: IssueRef; dependency: IssueDependency }) {
  const closed = dependency.isClosed;
  return (
    <Link
      to="/$owner/$repo/issues/$index"
      params={{ owner: issueRef.owner, repo: issueRef.name, index: String(dependency.index) }}
      title={dependency.title}
      className="group inline-flex min-w-0 max-w-full items-center gap-1.5 rounded-sm text-sm hover:text-(--color-primary) focus-visible:outline-2 focus-visible:outline-(--color-ring)"
    >
      {closed ? (
        <CircleCheck className="size-4 shrink-0 text-(--color-muted-foreground)" aria-hidden />
      ) : (
        <CircleDot className="size-4 shrink-0 text-(--color-success)" aria-hidden />
      )}
      <span className="shrink-0 tabular-nums text-(--color-muted-foreground)">#{dependency.index}</span>
      <span className="truncate group-hover:underline">{dependency.title}</span>
    </Link>
  );
}

// IssueBlockingBanner shows the blocking state above the conversation. A closed
// issue keeps its closed history and only gets the warning when a prerequisite
// reopens.
export function IssueBlockingBanner({ issueRef, data }: { issueRef: IssueRef; data: RepoIssueData }) {
  const { t } = useTranslation();
  const dependencies = data.dependencies;
  if (!dependencies || (!dependencies.blockingWarning && !dependencies.blocked)) {
    return null;
  }
  const warning = dependencies.blockingWarning;
  return (
    <div
      role="alert"
      className="mt-6 flex gap-3 rounded-md border border-(--color-warning)/40 bg-(--color-warning)/10 px-4 py-3 text-sm"
    >
      <TriangleAlert className="mt-0.5 size-5 shrink-0 text-(--color-warning)" aria-hidden />
      <div className="min-w-0">
        <p className="font-medium text-(--color-foreground)">
          {warning ? t("repo.issues.blockers.warning_closed") : t("repo.issues.blockers.blocked_open")}
        </p>
        {dependencies.openPrerequisites.length > 0 ? (
          <ul className="mt-1.5 flex flex-col gap-1">
            {dependencies.openPrerequisites.map((dependency) => (
              <li key={dependency.index}>
                <DependencyLink issueRef={issueRef} dependency={dependency} />
              </li>
            ))}
          </ul>
        ) : null}
      </div>
    </div>
  );
}

// BlockerRow is one direct blocker with a remove control for writers.
function BlockerRow({
  issueRef,
  dependency,
  canWrite,
  pending,
  onRemove,
}: {
  issueRef: IssueRef;
  dependency: IssueDependency;
  canWrite: boolean;
  pending: boolean;
  onRemove: (index: number) => void;
}) {
  const { t } = useTranslation();
  return (
    <li className="flex items-center gap-1">
      <div className="min-w-0 flex-1">
        <DependencyLink issueRef={issueRef} dependency={dependency} />
      </div>
      {canWrite ? (
        <Tooltip>
          <TooltipTrigger asChild>
            <Button
              type="button"
              variant="ghost"
              size="icon"
              className="size-8 shrink-0 text-(--color-muted-foreground) hover:text-(--color-destructive)"
              aria-label={`${t("repo.issues.blockers.remove")} #${dependency.index}`}
              disabled={pending}
              onClick={() => onRemove(dependency.index)}
            >
              <X className="size-4" aria-hidden />
            </Button>
          </TooltipTrigger>
          <TooltipContent>{t("repo.issues.blockers.remove")}</TooltipContent>
        </Tooltip>
      ) : null}
    </li>
  );
}

// IssueBlockersSection is the sidebar section of the "blocked by" relations,
// with the add control for repository writers and the read-only reverse list.
export function IssueBlockersSection({ issueRef, data }: { issueRef: IssueRef; data: RepoIssueData }) {
  const { t } = useTranslation();
  const router = useRouter();
  const [value, setValue] = useState("");
  const [error, setError] = useState<string | null>(null);

  const add = useMutation({
    mutationFn: (blockerIndex: number) => addRepoIssueBlocker(issueRef, blockerIndex),
    onSuccess: async () => {
      setValue("");
      setError(null);
      await router.invalidate();
    },
    onError: (err) => {
      if (err instanceof FormError) {
        setError(err.message);
      } else {
        toastError(err);
      }
    },
  });

  const remove = useMutation({
    mutationFn: (blockerIndex: number) => removeRepoIssueBlocker(issueRef, blockerIndex),
    onSuccess: async () => {
      await router.invalidate();
    },
    onError: (err) => toastError(err),
  });

  const onSubmit = (event: FormEvent) => {
    event.preventDefault();
    const index = parseIssueNumber(value);
    if (index === null) {
      setError(t("repo.issues.blocker_index_required"));
      return;
    }
    setError(null);
    add.mutate(index);
  };

  const dependencies = data.dependencies;
  const blockedBy = dependencies?.blockedBy ?? [];
  const blocks = dependencies?.blocks ?? [];
  const busy = add.isPending || remove.isPending;

  return (
    <SidebarSection title={t("repo.issues.blocked_by")}>
      {blockedBy.length > 0 ? (
        <ul className="flex flex-col gap-0.5">
          {blockedBy.map((dependency) => (
            <BlockerRow
              key={dependency.index}
              issueRef={issueRef}
              dependency={dependency}
              canWrite={data.viewerCanWrite}
              pending={busy}
              onRemove={(index) => remove.mutate(index)}
            />
          ))}
        </ul>
      ) : (
        <p className="text-sm text-(--color-muted-foreground)">{t("repo.issues.blockers.empty")}</p>
      )}

      {data.viewerCanWrite ? (
        <form onSubmit={onSubmit} className="mt-2" noValidate>
          <div className="flex gap-1.5">
            <Input
              type="text"
              inputMode="numeric"
              value={value}
              onChange={(event) => setValue(event.target.value)}
              placeholder={t("repo.issues.blockers.add_placeholder")}
              aria-label={t("repo.issues.blockers.add")}
              aria-invalid={Boolean(error) || undefined}
              aria-describedby={error ? "issue-blocker-error" : undefined}
              className="h-8 min-w-0 flex-1"
              disabled={add.isPending}
            />
            <Button
              type="submit"
              variant="outline"
              size="sm"
              className="h-8 shrink-0 px-2"
              disabled={add.isPending || value.trim() === ""}
              aria-label={t("repo.issues.blockers.add")}
            >
              <Plus className="size-4" aria-hidden />
            </Button>
          </div>
          {error ? (
            <p id="issue-blocker-error" role="alert" className="mt-1 text-xs text-(--color-destructive)">
              {error}
            </p>
          ) : null}
        </form>
      ) : null}

      {blocks.length > 0 ? (
        <div className="mt-3">
          <h3 className={cn("mb-1 text-xs font-semibold text-(--color-muted-foreground)")}>
            {t("repo.issues.blocks")}
          </h3>
          <ul className="flex flex-col gap-0.5">
            {blocks.map((dependency) => (
              <li key={dependency.index} className="min-w-0">
                <DependencyLink issueRef={issueRef} dependency={dependency} />
              </li>
            ))}
          </ul>
        </div>
      ) : null}
    </SidebarSection>
  );
}
