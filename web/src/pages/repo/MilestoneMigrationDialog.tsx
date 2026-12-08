import { useMutation, useQuery } from "@tanstack/react-query";
import { ArrowRightLeft, LoaderCircle } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";

import { FormAlert, FormField } from "@/components/FormField";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogBody,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  DialogTrigger,
} from "@/components/ui/dialog";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import {
  type RepoMilestone,
  type RepoMilestoneMigrationPreview,
  fetchRepoMilestoneMigrationPreview,
  fetchRepoMilestones,
  migrateRepoMilestone,
} from "@/lib/queries/repo";
import { FormError } from "@/lib/queries/request";
import { toastError } from "@/lib/toast-error";

function previewFromErrorBody(body: Record<string, unknown>): RepoMilestoneMigrationPreview | null {
  const candidate = body.preview;
  if (
    candidate &&
    typeof candidate === "object" &&
    "version" in candidate &&
    Array.isArray((candidate as { items?: unknown }).items)
  ) {
    return candidate as RepoMilestoneMigrationPreview;
  }
  return null;
}

// MilestoneMigrationButton opens the preview-and-confirm flow that moves the
// open issues of an open milestone to a successor and closes the old one.
export function MilestoneMigrationButton({
  owner,
  name,
  milestone,
  onMigrated,
}: {
  owner: string;
  name: string;
  milestone: RepoMilestone;
  // onMigrated refreshes the milestone list after the migration committed.
  onMigrated: () => Promise<void> | void;
}) {
  const { t } = useTranslation();
  const [open, setOpen] = useState(false);
  const [targetID, setTargetID] = useState("");
  const [conflictPreview, setConflictPreview] = useState<RepoMilestoneMigrationPreview | null>(null);
  const [conflictMessage, setConflictMessage] = useState<string | null>(null);

  // Successors are the other open milestones of the repository. Page through
  // the list so a repository with many milestones still offers every target.
  const targetsQuery = useQuery({
    queryKey: ["repo", owner, name, "milestones", "migration-targets"],
    queryFn: async () => {
      const first = await fetchRepoMilestones(owner, name, false, 1);
      const rest = await Promise.all(
        Array.from({ length: Math.max(0, first.totalPages - 1) }, (_, i) =>
          fetchRepoMilestones(owner, name, false, i + 2),
        ),
      );
      return [first, ...rest].flatMap((page) => page.items);
    },
    enabled: open,
    staleTime: 60_000,
  });
  const targets = (targetsQuery.data ?? []).filter((m) => m.id !== milestone.id && !m.isClosed);

  // With a single successor, use it as the default choice without storing it,
  // so the preview loads as soon as the dialog opens.
  const defaultTargetID = targets.length === 1 ? String(targets[0].id) : "";
  const effectiveTargetID = targetID || defaultTargetID;
  const selectedTargetID = Number(effectiveTargetID) > 0 ? Number(effectiveTargetID) : undefined;
  const previewQuery = useQuery({
    queryKey: ["repo", owner, name, "milestone-migration-preview", milestone.id, selectedTargetID],
    queryFn: () => fetchRepoMilestoneMigrationPreview(owner, name, milestone.id, selectedTargetID as number),
    enabled: open && selectedTargetID !== undefined,
  });

  // A 409 answer carries the fresh preview, which replaces the stale one until
  // the user picks another target.
  const preview = conflictPreview ?? previewQuery.data ?? null;
  const selectedTargetName =
    preview?.targetMilestone.name ?? targets.find((m) => String(m.id) === effectiveTargetID)?.name;

  const resetState = () => {
    setTargetID("");
    setConflictPreview(null);
    setConflictMessage(null);
  };

  const handleOpenChange = (next: boolean) => {
    if (migrate.isPending) return;
    setOpen(next);
    if (!next) resetState();
  };

  const handleTargetChange = (value: string) => {
    setTargetID(value);
    setConflictPreview(null);
    setConflictMessage(null);
  };

  const migrate = useMutation({
    mutationFn: () =>
      migrateRepoMilestone(owner, name, milestone.id, {
        targetMilestoneID: preview?.targetMilestone.id ?? selectedTargetID ?? 0,
        version: preview?.version ?? "",
      }),
    onSuccess: async (result) => {
      const targetName = preview?.targetMilestone.name ?? selectedTargetName ?? "";
      toast.success(
        t(result.movedCount === 1 ? "repo.milestones.migrate_success_one" : "repo.milestones.migrate_success_other", {
          count: result.movedCount,
          old: milestone.name,
          target: targetName,
        }),
      );
      resetState();
      setOpen(false);
      await onMigrated();
    },
    onError: (err) => {
      if (err instanceof FormError && err.status === 409) {
        const fresh = previewFromErrorBody(err.body);
        if (fresh) {
          setConflictPreview(fresh);
          setConflictMessage(t("repo.milestones.migrate_conflict"));
          return;
        }
      }
      toastError(err);
    },
  });

  const previewLoading = previewQuery.isLoading && !preview;
  const previewError = previewQuery.isError && !preview;
  const canConfirm = !!preview && preview.openIssueCount > 0 && !migrate.isPending;

  return (
    <Dialog open={open} onOpenChange={handleOpenChange}>
      <DialogTrigger asChild>
        <Button
          type="button"
          variant="outline"
          size="sm"
          aria-label={`${t("repo.milestones.migrate")} ${milestone.name}`}
        >
          <ArrowRightLeft className="size-4" aria-hidden />
          {t("repo.milestones.migrate")}
        </Button>
      </DialogTrigger>
      <DialogContent>
        <DialogHeader>
          <DialogTitle className="wrap-anywhere">
            {t("repo.milestones.migrate_title", { old: milestone.name })}
          </DialogTitle>
          <DialogDescription>{t("repo.milestones.migrate_description")}</DialogDescription>
        </DialogHeader>
        <DialogBody>
          <FormField id="milestone-migration-target" label={t("repo.milestones.migrate_target")} invalid={false}>
            <Select
              value={effectiveTargetID}
              onValueChange={handleTargetChange}
              disabled={targetsQuery.isLoading || migrate.isPending}
            >
              <SelectTrigger id="milestone-migration-target" aria-label={t("repo.milestones.migrate_target")}>
                <SelectValue placeholder={t("repo.milestones.migrate_target_placeholder")} />
              </SelectTrigger>
              <SelectContent>
                {targets.map((target) => (
                  <SelectItem key={target.id} value={String(target.id)}>
                    {target.name}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </FormField>

          {targetsQuery.isLoading ? (
            <p className="mt-3 flex items-center gap-2 text-sm text-(--color-muted-foreground)">
              <LoaderCircle className="size-4 animate-spin" aria-hidden />
              {t("repo.milestones.migrate_target_loading")}
            </p>
          ) : targets.length === 0 && selectedTargetID === undefined ? (
            <p className="mt-3 rounded-md border border-(--color-border) bg-(--color-surface) px-3 py-2 text-sm text-(--color-muted-foreground)">
              {t("repo.milestones.migrate_no_targets")}
            </p>
          ) : null}

          {conflictMessage ? (
            <div className="mt-3">
              <FormAlert message={conflictMessage} />
            </div>
          ) : null}

          {selectedTargetID !== undefined ? (
            <div className="mt-4">
              {previewLoading ? (
                <p className="flex items-center gap-2 text-sm text-(--color-muted-foreground)" role="status">
                  <LoaderCircle className="size-4 animate-spin" aria-hidden />
                  {t("repo.milestones.migrate_preview_loading")}
                </p>
              ) : previewError ? (
                <div className="flex flex-col items-start gap-2">
                  <FormAlert message={t("repo.milestones.migrate_preview_error")} />
                  <Button
                    type="button"
                    variant="ghost"
                    size="sm"
                    onClick={() => {
                      void previewQuery.refetch();
                    }}
                  >
                    {t("repo.milestones.migrate_preview_retry")}
                  </Button>
                </div>
              ) : preview ? (
                <>
                  <p className="text-sm">
                    {t(
                      preview.openIssueCount === 1
                        ? "repo.milestones.migrate_will_move_one"
                        : "repo.milestones.migrate_will_move_other",
                      { count: preview.openIssueCount, target: preview.targetMilestone.name },
                    )}
                  </p>
                  <p className="mt-1 text-sm text-(--color-muted-foreground)">
                    {t(
                      preview.closedIssueCount === 1
                        ? "repo.milestones.migrate_closed_stay_one"
                        : "repo.milestones.migrate_closed_stay_other",
                      { count: preview.closedIssueCount, old: preview.oldMilestone.name },
                    )}
                  </p>
                  {preview.items.length > 0 ? (
                    <>
                      <h3 className="mt-3 text-xs font-semibold uppercase tracking-wide text-(--color-muted-foreground)">
                        {t("repo.milestones.migrate_issues_heading")}
                      </h3>
                      <ul
                        aria-label={t("repo.milestones.migrate_issues_heading")}
                        className="mt-1 max-h-48 overflow-y-auto rounded-md border border-(--color-border)"
                      >
                        {preview.items.map((issue) => (
                          <li
                            key={issue.issueID}
                            className="flex gap-2 border-b border-(--color-border) px-3 py-2 text-sm last:border-b-0"
                          >
                            <span className="shrink-0 tabular-nums text-(--color-muted-foreground)">
                              #{issue.index}
                            </span>
                            <span className="wrap-anywhere">{issue.title}</span>
                          </li>
                        ))}
                      </ul>
                    </>
                  ) : (
                    <p className="mt-3 rounded-md border border-(--color-border) bg-(--color-surface) px-3 py-2 text-sm text-(--color-muted-foreground)">
                      {t("repo.milestones.migrate_empty")}
                    </p>
                  )}
                </>
              ) : null}
            </div>
          ) : null}
        </DialogBody>
        <DialogFooter>
          <Button type="button" variant="outline" onClick={() => setOpen(false)} disabled={migrate.isPending}>
            {t("repo.milestones.cancel")}
          </Button>
          <Button
            type="button"
            onClick={() => migrate.mutate()}
            disabled={!canConfirm}
            aria-busy={migrate.isPending || undefined}
          >
            {migrate.isPending ? (
              <LoaderCircle className="size-4 animate-spin" aria-hidden />
            ) : (
              <ArrowRightLeft className="size-4" aria-hidden />
            )}
            {migrate.isPending ? t("repo.milestones.migrate_submitting") : t("repo.milestones.migrate_confirm")}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
