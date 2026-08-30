import { useEffect, useMemo, useRef, useState, type WheelEvent } from "react";
import { toast } from "sonner";
import {
  Check,
  CheckCircle2,
  ChevronsUpDown,
  HelpCircle,
  ListTree,
  MoreHorizontal,
  Pause,
  PencilLine,
  Plus,
  Play,
  RefreshCw,
  Trash2,
  XCircle,
} from "lucide-react";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import {
  Command,
  CommandEmpty,
  CommandGroup,
  CommandInput,
  CommandItem,
  CommandList,
  CommandSeparator,
} from "@/components/ui/command";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import {
  Popover,
  PopoverContent,
  PopoverTrigger,
} from "@/components/ui/popover";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import {
  Tooltip,
  TooltipContent,
  TooltipTrigger,
} from "@/components/ui/tooltip";
import { useConfirm } from "@/components/ui/confirm-dialog";
import { apiFetch } from "@/lib/api";
import { formatRatio, relativeTime } from "@/lib/format";
import { useChannels } from "@/lib/queries";
import { cn } from "@/lib/utils";
import type {
  Channel,
  RateSnapshot,
  UpstreamSyncLog,
  UpstreamSyncLogPage,
  UpstreamSyncHealthCheckMode,
  UpstreamSyncRateConvertMode,
  UpstreamSyncSchedulingPolicy,
  UpstreamSyncGroup,
  UpstreamSyncAccount,
  UpstreamSyncAccountHealth,
  UpstreamSyncTarget,
  UpstreamSyncTargetGroup,
  UpstreamSyncTargetProxy,
} from "@/lib/api-types";
import {
  normalizeUpstreamPlatform as normalizePlatform,
  rateSnapshotPlatforms,
  upstreamPlatformLabel as platformLabel,
  upstreamPlatformOptions as syncPlatformOptions,
} from "@/lib/upstream-platform";
import { UpstreamPlatformIcon } from "@/components/upstream-platform-icon";

interface TargetForm {
  id?: number;
  name: string;
  base_url: string;
  admin_api_key: string;
  enabled: boolean;
}

interface SyncGroupForm {
  id?: number;
  display_name: string;
  name_template: string;
  target_id: number;
  target_group_ids: number[];
  platform: string;
  model_limits_mode: string;
  model_limits: string;
  pool_mode_enabled: boolean;
  pool_mode_retry_count: number;
  pool_mode_retry_status_codes: string;
  custom_error_codes_enabled: boolean;
  custom_error_codes: string;
  rate_sort_direction: "asc" | "desc";
  account_rate_protection_enabled: boolean;
  account_rate_pause_threshold: number;
  account_rate_resume_threshold: number;
  health_check_enabled: boolean;
  health_first_token_threshold_ms: number;
  health_failure_threshold: number;
  health_recovery_threshold: number;
  health_use_upstream_status: boolean;
  health_upstream_status_max_age_seconds: number;
  target_group_rate_adjustment_enabled: boolean;
  target_group_rate_average_threshold: number;
  target_group_rate_high_threshold: number;
  target_group_rate_high_percentage: number;
  target_group_rate_adjusted_value: number;
  target_group_rate_restore_enabled: boolean;
  target_group_rate_cooldown_minutes: number;
  target_group_rate_adjustment_active: boolean;
  target_group_rate_last_changed_at?: string | null;
  accounts: SyncAccountForm[];
  enabled: boolean;
}

interface SyncAccountForm {
  id?: number;
  source_channel_id: number;
  source_group_id: string;
  source_group_name: string;
  proxy_id: string;
  concurrency: number;
  weight: number;
  rate_convert_mode: UpstreamSyncRateConvertMode;
  rate_convert_value: number;
  enabled: boolean;
  scheduling_policy: UpstreamSyncSchedulingPolicy;
  test_enabled: boolean;
  test_model: string;
  health_check_mode: UpstreamSyncHealthCheckMode;
  health_test_model: string;
  model_whitelist: string[];
}

const emptyTargetForm: TargetForm = {
  name: "",
  base_url: "",
  admin_api_key: "",
  enabled: true,
};

const emptySyncGroupForm: SyncGroupForm = {
  display_name: "",
  name_template: "sync-{同步分组ID}",
  target_id: 0,
  target_group_ids: [],
  platform: "openai",
  model_limits_mode: "sync_upstream",
  model_limits: "",
  pool_mode_enabled: false,
  pool_mode_retry_count: 10,
  pool_mode_retry_status_codes: "",
  custom_error_codes_enabled: false,
  custom_error_codes: "",
  rate_sort_direction: "asc",
  account_rate_protection_enabled: false,
  account_rate_pause_threshold: 0,
  account_rate_resume_threshold: 0,
  health_check_enabled: false,
  health_first_token_threshold_ms: 10000,
  health_failure_threshold: 2,
  health_recovery_threshold: 2,
  health_use_upstream_status: true,
  health_upstream_status_max_age_seconds: 300,
  target_group_rate_adjustment_enabled: false,
  target_group_rate_average_threshold: 0,
  target_group_rate_high_threshold: 0,
  target_group_rate_high_percentage: 0,
  target_group_rate_adjusted_value: 0,
  target_group_rate_restore_enabled: true,
  target_group_rate_cooldown_minutes: 10,
  target_group_rate_adjustment_active: false,
  target_group_rate_last_changed_at: null,
  accounts: [],
  enabled: true,
};

const emptySyncAccountForm: SyncAccountForm = {
  source_channel_id: 0,
  source_group_id: "",
  source_group_name: "",
  proxy_id: "",
  concurrency: 10,
  weight: 1,
  rate_convert_mode: "raw",
  rate_convert_value: 1,
  enabled: true,
  scheduling_policy: "auto",
  test_enabled: false,
  test_model: "",
  health_check_mode: "inherit",
  health_test_model: "",
  model_whitelist: [],
};

const modelOptions = [
  { value: "__sync_upstream__", label: "同步上游模型" },
  { value: "__custom__", label: "自定义输入" },
];

const LOG_DIALOG_PAGE_SIZE = 20;

function num(value: string) {
  return Number(value || 0);
}

function accountToForm(account: UpstreamSyncAccount): SyncAccountForm {
  return {
    id: account.id,
    source_channel_id: account.source_channel_id,
    source_group_id:
      account.source_group_id == null ? "" : String(account.source_group_id),
    source_group_name: account.source_group_name ?? "",
    proxy_id: account.proxy_id == null ? "" : String(account.proxy_id),
    concurrency: account.concurrency || 10,
    weight: account.weight || 1,
    rate_convert_mode: account.rate_convert_mode || "raw",
    rate_convert_value: account.rate_convert_value ?? 1,
    enabled: account.enabled,
    scheduling_policy: account.scheduling_policy ?? "auto",
    test_enabled: account.test_enabled ?? false,
    test_model: account.test_model ?? "",
    health_check_mode: account.health_check_mode ?? "inherit",
    health_test_model: account.health_test_model ?? "",
    model_whitelist: uniqueModels(account.model_whitelist ?? []),
  };
}

function accountRateMultiplier(
  account: SyncAccountForm,
  groups: RateSnapshot[],
  channel?: Channel,
) {
  if (account.rate_convert_mode === "custom") return account.rate_convert_value;
  const sourceGroupName = account.source_group_name.trim();
  const sourceGroupID = Number(account.source_group_id || 0);
  const sourceRatio =
    (sourceGroupName
      ? groups.find((group) => group.model_name === sourceGroupName)?.ratio
      : groups.find((group) => group.remote_group_id === sourceGroupID)
          ?.ratio) ?? 1;
  const multiplier = channel?.recharge_multiplier;
  const convertedRatio =
    multiplier != null && multiplier > 0
      ? channel?.recharge_multiplier_mode === "multiply"
        ? sourceRatio * multiplier
        : sourceRatio / multiplier
      : sourceRatio;
  const effectiveRatio = Number(convertedRatio.toFixed(4));
  switch (account.rate_convert_mode) {
    case "multiply_100":
      return effectiveRatio * 100;
    case "divide_100":
      return effectiveRatio / 100;
    default:
      return effectiveRatio;
  }
}

function sortSyncAccountRows(
  accounts: SyncAccountForm[],
  sourceGroupsByChannel: Record<number, RateSnapshot[]>,
  direction: "asc" | "desc",
  channels: Channel[] = [],
) {
  const rateDirection = direction === "desc" ? -1 : 1;
  return accounts
    .map((account, index) => ({
      account,
      index,
      rate: accountRateMultiplier(
        account,
        account.source_channel_id
          ? (sourceGroupsByChannel[account.source_channel_id] ?? [])
          : [],
        channels.find((channel) => channel.id === account.source_channel_id),
      ),
    }))
    .sort((a, b) => {
      const rateDiff = (a.rate - b.rate) * rateDirection;
      if (rateDiff !== 0) return rateDiff;
      const weightDiff = b.account.weight - a.account.weight;
      return weightDiff === 0 ? a.index - b.index : weightDiff;
    });
}

function formatRate(value: number) {
  if (!Number.isFinite(value)) return "0";
  return Number(value.toFixed(8)).toString();
}

function sourceGroupOptionValue(group: RateSnapshot) {
  return group.remote_group_id == null
    ? `name:${group.model_name}`
    : `id:${group.remote_group_id}`;
}

function sourceGroupSelectValue(account: SyncAccountForm) {
  // 有 remote id 时优先 id 匹配选项（sub2api）；名称仅用于展示
  if (account.source_group_id) return `id:${account.source_group_id}`;
  if (account.source_group_name.trim()) {
    return `name:${account.source_group_name.trim()}`;
  }
  return "none";
}

function selectedSourceGroup(
  account: SyncAccountForm,
  groups: RateSnapshot[],
) {
  const value = sourceGroupSelectValue(account);
  return groups.find((group) => sourceGroupOptionValue(group) === value);
}

function sourceGroupSupportsPlatform(group: RateSnapshot, platform: string) {
  const normalized = normalizePlatform(platform);
  return rateSnapshotPlatforms(group).some((item) => item === normalized);
}

function accountForPlatform(
  account: SyncAccountForm,
  platform: string,
  groupsByChannel: Record<number, RateSnapshot[]>,
) {
  if (!account.source_channel_id) return account;
  const selected = selectedSourceGroup(
    account,
    groupsByChannel[account.source_channel_id] ?? [],
  );
  if (!selected || sourceGroupSupportsPlatform(selected, platform)) {
    return account;
  }
  return {
    ...account,
    source_group_id: "",
    source_group_name: "",
    test_model: "",
    health_test_model: "",
    model_whitelist: [],
  };
}

function normalizeModelInput(value: string) {
  return value
    .split(",")
    .map((item) => item.trim())
    .filter(Boolean)
    .filter((item, index, list) => list.indexOf(item) === index)
    .join(",");
}

function splitModelInput(value: string) {
  const normalized = normalizeModelInput(value);
  return normalized ? normalized.split(",") : [];
}

function uniqueModels(list: string[]) {
  return list
    .map((item) => item.trim())
    .filter(Boolean)
    .filter((item, index, all) => all.indexOf(item) === index);
}

function scrollCommandListWithWheel(event: WheelEvent<HTMLDivElement>) {
  const list = event.currentTarget;
  if (list.scrollHeight <= list.clientHeight) return;
  const unit = event.deltaMode === 1 ? 16 : event.deltaMode === 2 ? list.clientHeight : 1;
  list.scrollTop += event.deltaY * unit;
  // Popover 位于 Dialog 的 portal 外层时，Dialog 的滚动锁会拦截默认 wheel；
  // 在真正可滚动的列表上消费事件，避免滚轮被外层表格或弹窗吞掉。
  event.preventDefault();
  event.stopPropagation();
}

function ModelWhitelistPicker({
  value,
  models,
  loading,
  disabled,
  onChange,
}: {
  value: string[];
  models: string[];
  loading?: boolean;
  disabled?: boolean;
  onChange: (models: string[]) => void;
}) {
  const [open, setOpen] = useState(false);
  const selected = uniqueModels(value);
  const modelList = uniqueModels([...models, ...selected]);
  const selectedSet = new Set(selected);
  const label = selected.length === 0 ? "全部上游模型" : `已选 ${selected.length} 个`;

  function toggle(model: string) {
    onChange(
      selectedSet.has(model)
        ? selected.filter((item) => item !== model)
        : [...selected, model],
    );
  }

  return (
    <Popover open={open} onOpenChange={setOpen}>
      <PopoverTrigger asChild>
        <Button
          type="button"
          variant="outline"
          role="combobox"
          aria-expanded={open}
          disabled={disabled}
          className="h-10 w-56 justify-between tabular-nums"
        >
          <span className="min-w-0 truncate">{disabled ? "使用分组自定义模型" : label}</span>
          <ChevronsUpDown className="ml-2 size-3.5 shrink-0 opacity-50" />
        </Button>
      </PopoverTrigger>
      <PopoverContent className="w-72 p-0" align="start">
        <Command>
          <CommandInput placeholder="搜索模型" />
          <CommandList onWheelCapture={scrollCommandListWithWheel}>
            <CommandEmpty>没有匹配模型</CommandEmpty>
            <CommandGroup>
              <CommandItem value="全部上游模型" onSelect={() => onChange([])}>
                <Check
                  className={cn(
                    "size-4",
                    selected.length === 0 ? "opacity-100" : "opacity-0",
                  )}
                />
                <span>全部上游模型</span>
                <span className="ml-auto text-[11px] text-muted-foreground">默认</span>
              </CommandItem>
            </CommandGroup>
            <CommandSeparator />
            <CommandGroup>
              {loading ? (
                <CommandItem value="模型加载中" disabled>
                  模型加载中
                </CommandItem>
              ) : null}
              {!loading && modelList.length === 0 ? (
                <CommandItem value="暂无可选模型" disabled>
                  请先选择源渠道和源分组
                </CommandItem>
              ) : null}
              {modelList.map((model) => (
                <CommandItem key={model} value={model} onSelect={() => toggle(model)}>
                  <Check
                    className={cn(
                      "size-4",
                      selectedSet.has(model) ? "opacity-100" : "opacity-0",
                    )}
                  />
                  <span className="truncate">{model}</span>
                </CommandItem>
              ))}
            </CommandGroup>
          </CommandList>
        </Command>
      </PopoverContent>
    </Popover>
  );
}

function TestModelPicker({
  enabled,
  value,
  models,
  loading,
  onChange,
}: {
  enabled: boolean;
  value: string;
  models: string[];
  loading?: boolean;
  onChange: (enabled: boolean, model: string) => void;
}) {
  const [open, setOpen] = useState(false);
  const [query, setQuery] = useState("");
  const selectedModel = value.trim();
  const customModel = query.trim();
  const modelList = uniqueModels([...models, selectedModel]);
  const hasCustomModel =
    customModel &&
    !modelList.some((model) => model.toLowerCase() === customModel.toLowerCase());
  const label = !enabled ? "不测试" : selectedModel || "自动选择";

  useEffect(() => {
    if (!open) setQuery("");
  }, [open]);

  function select(enabled: boolean, model: string) {
    onChange(enabled, model);
    setOpen(false);
  }

  return (
    <Popover open={open} onOpenChange={setOpen}>
      <PopoverTrigger asChild>
        <Button
          type="button"
          variant="outline"
          role="combobox"
          aria-expanded={open}
          className="h-9 w-56 justify-between"
        >
          <span className="min-w-0 truncate">{label}</span>
          <ChevronsUpDown className="ml-2 size-3.5 shrink-0 opacity-50" />
        </Button>
      </PopoverTrigger>
      <PopoverContent className="w-64 p-0" align="start">
        <Command>
          <CommandInput
            value={query}
            onValueChange={setQuery}
            placeholder="搜索或输入模型"
          />
          <CommandList>
            <CommandEmpty>没有匹配模型</CommandEmpty>
            <CommandGroup>
              <CommandItem value="不测试" onSelect={() => select(false, "")}>
                <Check
                  className={cn(
                    "size-4",
                    !enabled ? "opacity-100" : "opacity-0",
                  )}
                />
                不测试
              </CommandItem>
              <CommandItem value="自动选择" onSelect={() => select(true, "")}>
                <Check
                  className={cn(
                    "size-4",
                    enabled && !selectedModel ? "opacity-100" : "opacity-0",
                  )}
                />
                自动选择
              </CommandItem>
            </CommandGroup>
            <CommandSeparator />
            <CommandGroup>
              {loading ? (
                <CommandItem value="模型加载中" disabled>
                  模型加载中
                </CommandItem>
              ) : null}
              {!loading && modelList.length === 0 ? (
                <CommandItem value="暂无可选模型" disabled>
                  暂无可选模型
                </CommandItem>
              ) : null}
              {modelList.map((model) => (
                <CommandItem
                  key={model}
                  value={model}
                  onSelect={() => select(true, model)}
                >
                  <Check
                    className={cn(
                      "size-4",
                      enabled && selectedModel === model
                        ? "opacity-100"
                        : "opacity-0",
                    )}
                  />
                  <span className="truncate">{model}</span>
                </CommandItem>
              ))}
              {hasCustomModel ? (
                <CommandItem
                  value={`自定义 ${customModel}`}
                  onSelect={() => select(true, customModel)}
                >
                  <Check className="size-4 opacity-0" />
                  <span className="min-w-0 truncate">
                    使用自定义：{customModel}
                  </span>
                </CommandItem>
              ) : null}
            </CommandGroup>
          </CommandList>
        </Command>
      </PopoverContent>
    </Popover>
  );
}

export function UpstreamSyncSettings() {
  const channels = useChannels();
  const { confirm, dialog } = useConfirm();
  const [targets, setTargets] = useState<UpstreamSyncTarget[]>([]);
  const [syncGroupList, setSyncGroupList] = useState<UpstreamSyncGroup[]>([]);
  const [targetGroups, setTargetGroups] = useState<UpstreamSyncTargetGroup[]>(
    [],
  );
  const [targetProxies, setTargetProxies] = useState<UpstreamSyncTargetProxy[]>(
    [],
  );
  const [sourceGroupsByChannel, setSourceGroupsByChannel] = useState<
    Record<number, RateSnapshot[]>
  >({});
  const [logs, setLogs] = useState<UpstreamSyncLog[]>([]);
  const [targetForm, setTargetForm] = useState<TargetForm>(emptyTargetForm);
  const [syncGroupForm, setSyncGroupForm] =
    useState<SyncGroupForm>(emptySyncGroupForm);
  const [selectedTargetID, setSelectedTargetID] = useState<number | null>(null);
  const [targetDialogOpen, setTargetDialogOpen] = useState(false);
  const [syncGroupDialogOpen, setSyncGroupDialogOpen] = useState(false);
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState<string | null>(null);
  const [logSyncGroupID, setLogSyncGroupID] = useState<number | null>(null);
  const [logPage, setLogPage] = useState(1);
  const [logMeta, setLogMeta] = useState({ total: 0, pages: 1 });
  const [logLoading, setLogLoading] = useState(false);
  const [logError, setLogError] = useState<string | null>(null);

  useEffect(() => {
    void loadBase();
  }, []);

  useEffect(() => {
    if (!syncGroupForm.target_id) {
      setTargetGroups([]);
      setTargetProxies([]);
      return;
    }
    void loadTargetGroups(syncGroupForm.target_id);
    void loadTargetProxies(syncGroupForm.target_id);
  }, [syncGroupForm.target_id]);

  useEffect(() => {
    if (!logSyncGroupID) return;
    let cancelled = false;
    setLogLoading(true);
    setLogError(null);
    apiFetch<UpstreamSyncLogPage>(
      `/upstream-sync/sync-groups/${logSyncGroupID}/logs?page=${logPage}&page_size=${LOG_DIALOG_PAGE_SIZE}`,
    )
      .then((res) => {
        if (cancelled) return;
        const next = Array.isArray(res?.items) ? res.items : [];
        setLogs((prev) => (logPage === 1 ? next : [...prev, ...next]));
        setLogMeta({
          total: res?.total ?? 0,
          pages: Math.max(1, res?.pages ?? 1),
        });
      })
      .catch((err) => {
        if (cancelled) return;
        setLogError(err instanceof Error ? err.message : "加载日志失败");
      })
      .finally(() => {
        if (!cancelled) setLogLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [logSyncGroupID, logPage]);

  const targetSyncGroups = useMemo(
    () =>
      syncGroupList.filter(
        (syncGroup) => syncGroup.target_id === selectedTargetID,
      ),
    [syncGroupList, selectedTargetID],
  );

  const activeLogSyncGroup = useMemo(
    () =>
      syncGroupList.find((syncGroup) => syncGroup.id === logSyncGroupID) ??
      null,
    [syncGroupList, logSyncGroupID],
  );

  async function loadBase() {
    setLoading(true);
    try {
      const [targetList, syncGroups] = await Promise.all([
        apiFetch<UpstreamSyncTarget[]>("/upstream-sync/targets"),
        apiFetch<UpstreamSyncGroup[]>("/upstream-sync/sync-groups"),
      ]);
      setTargets(targetList);
      setSyncGroupList(syncGroups);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "加载上游动态同步失败");
    } finally {
      setLoading(false);
    }
  }

  async function loadTargetGroups(targetID: number) {
    try {
      const list = await apiFetch<UpstreamSyncTargetGroup[]>(
        `/upstream-sync/targets/${targetID}/groups?include_missing=1`,
      );
      setTargetGroups(list);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "加载目标分组失败");
    }
  }

  async function loadTargetProxies(targetID: number) {
    try {
      const list = await apiFetch<UpstreamSyncTargetProxy[]>(
        `/upstream-sync/targets/${targetID}/proxies`,
      );
      setTargetProxies(list);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "加载目标代理失败");
    }
  }

  async function loadSourceGroups(channelID: number) {
    if (!channelID) return;
    try {
      const list = await apiFetch<RateSnapshot[]>(
        `/channels/${channelID}/rates`,
      );
      setSourceGroupsByChannel((prev) => ({ ...prev, [channelID]: list }));
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "加载源分组失败");
    }
  }

  function openGroupManagement(target: UpstreamSyncTarget) {
    if (selectedTargetID === target.id) {
      setSelectedTargetID(null);
      setLogs([]);
      setLogSyncGroupID(null);
      return;
    }
    setSelectedTargetID(target.id);
    setLogs([]);
    setLogSyncGroupID(null);
    void loadTargetGroups(target.id);
    void loadTargetProxies(target.id);
  }

  function openNewSyncGroupDialog(targetID = selectedTargetID) {
    if (!targetID) return;
    setSelectedTargetID(targetID);
    setSyncGroupForm({
      ...emptySyncGroupForm,
      target_id: targetID,
      accounts: [{ ...emptySyncAccountForm }],
    });
    setSyncGroupDialogOpen(true);
    void loadTargetGroups(targetID);
    void loadTargetProxies(targetID);
  }

  function openEditSyncGroupDialog(syncGroup: UpstreamSyncGroup) {
    const form = syncGroupToForm(syncGroup);
    setSyncGroupForm(form);
    setSyncGroupDialogOpen(true);
    void loadTargetGroups(syncGroup.target_id);
    void loadTargetProxies(syncGroup.target_id);
    form.accounts.forEach((account) => {
      if (account.source_channel_id)
        void loadSourceGroups(account.source_channel_id);
    });
  }

  function openTargetDialog(target?: UpstreamSyncTarget) {
    setTargetForm(
      target
        ? {
            id: target.id,
            name: target.name,
            base_url: target.base_url,
            admin_api_key: "",
            enabled: target.enabled,
          }
        : emptyTargetForm,
    );
    setTargetDialogOpen(true);
  }

  async function saveTarget() {
    setBusy("target");
    try {
      const path = targetForm.id
        ? `/upstream-sync/targets/${targetForm.id}`
        : "/upstream-sync/targets";
      const method = targetForm.id ? "PUT" : "POST";
      await apiFetch(path, {
        method,
        body: JSON.stringify(targetForm),
      });
      setTargetForm(emptyTargetForm);
      setTargetDialogOpen(false);
      await loadBase();
      toast.success("Sub2API 上游已保存");
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "保存 Sub2API 上游失败");
    } finally {
      setBusy(null);
    }
  }

  async function checkTarget(target: UpstreamSyncTarget) {
    setBusy(`check-${target.id}`);
    try {
      await apiFetch(`/upstream-sync/targets/${target.id}/check`, {
        method: "POST",
      });
      await loadBase();
      toast.success(`${target.name} 检测通过`);
    } catch (err) {
      await loadBase();
      toast.error(err instanceof Error ? err.message : "检测失败");
    } finally {
      setBusy(null);
    }
  }

  async function syncTargetGroups(target: UpstreamSyncTarget) {
    setBusy(`groups-${target.id}`);
    try {
      await apiFetch(`/upstream-sync/targets/${target.id}/groups/sync`, {
        method: "POST",
      });
      if (
        syncGroupForm.target_id === target.id ||
        selectedTargetID === target.id
      ) {
        await loadTargetGroups(target.id);
        await loadTargetProxies(target.id);
      }
      toast.success(`${target.name} 分组已同步`);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "同步分组失败");
    } finally {
      setBusy(null);
    }
  }

  async function refreshSyncGroups(target: UpstreamSyncTarget) {
    setBusy(`sync-groups-refresh-${target.id}`);
    try {
      const syncGroups = await apiFetch<UpstreamSyncGroup[]>(
        "/upstream-sync/sync-groups",
      );
      setSyncGroupList(syncGroups);
      toast.success(`${target.name} 同步分组列表已刷新`);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "刷新同步分组列表失败");
    } finally {
      setBusy(null);
    }
  }

  async function deleteTarget(target: UpstreamSyncTarget) {
    const ok = await confirm({
      title: `删除 Sub2API 上游 ${target.name}？`,
      description: "会同时删除该上游下的本地同步分组、分组缓存和执行日志。",
      confirmLabel: "删除",
      destructive: true,
    });
    if (!ok) return;
    setBusy(`delete-target-${target.id}`);
    try {
      await apiFetch(`/upstream-sync/targets/${target.id}`, {
        method: "DELETE",
      });
      if (selectedTargetID === target.id) {
        setSelectedTargetID(null);
      }
      await loadBase();
      toast.success("Sub2API 上游已删除");
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "删除 Sub2API 上游失败");
    } finally {
      setBusy(null);
    }
  }

  function syncGroupToForm(syncGroup: UpstreamSyncGroup): SyncGroupForm {
    return {
      id: syncGroup.id,
      display_name: syncGroup.display_name || syncGroup.name,
      name_template: syncGroup.name_template,
      target_id: syncGroup.target_id,
      target_group_ids: syncGroup.target_group_ids ?? [],
      platform: normalizePlatform(syncGroup.platform),
      model_limits_mode:
        syncGroup.model_limits_mode === "sync_upstream"
          ? "sync_upstream"
          : "custom",
      model_limits: syncGroup.model_limits ?? "",
      pool_mode_enabled: syncGroup.pool_mode_enabled,
      pool_mode_retry_count: syncGroup.pool_mode_retry_count,
      pool_mode_retry_status_codes:
        syncGroup.pool_mode_retry_status_codes ?? "",
      custom_error_codes_enabled: syncGroup.custom_error_codes_enabled,
      custom_error_codes: syncGroup.custom_error_codes ?? "",
      rate_sort_direction: syncGroup.rate_sort_direction || "asc",
      account_rate_protection_enabled:
        syncGroup.account_rate_protection_enabled ?? false,
      account_rate_pause_threshold:
        syncGroup.account_rate_pause_threshold ?? 0,
      account_rate_resume_threshold:
        syncGroup.account_rate_resume_threshold ?? 0,
      health_check_enabled: syncGroup.health_check_enabled ?? false,
      health_first_token_threshold_ms:
        syncGroup.health_first_token_threshold_ms ?? 10000,
      health_failure_threshold: syncGroup.health_failure_threshold ?? 2,
      health_recovery_threshold: syncGroup.health_recovery_threshold ?? 2,
      health_use_upstream_status:
        syncGroup.health_use_upstream_status ?? true,
      health_upstream_status_max_age_seconds:
        syncGroup.health_upstream_status_max_age_seconds ?? 300,
      target_group_rate_adjustment_enabled:
        syncGroup.target_group_rate_adjustment_enabled ?? false,
      target_group_rate_average_threshold:
        syncGroup.target_group_rate_average_threshold ?? 0,
      target_group_rate_high_threshold:
        syncGroup.target_group_rate_high_threshold ?? 0,
      target_group_rate_high_percentage:
        syncGroup.target_group_rate_high_percentage ?? 0,
      target_group_rate_adjusted_value:
        syncGroup.target_group_rate_adjusted_value ?? 0,
      target_group_rate_restore_enabled:
        syncGroup.target_group_rate_restore_enabled ?? true,
      target_group_rate_cooldown_minutes:
        syncGroup.target_group_rate_cooldown_minutes ?? 10,
      target_group_rate_adjustment_active:
        syncGroup.target_group_rate_adjustment_active ?? false,
      target_group_rate_last_changed_at:
        syncGroup.target_group_rate_last_changed_at ?? null,
      accounts:
        syncGroup.accounts?.length > 0
          ? syncGroup.accounts.map(accountToForm)
          : [{ ...emptySyncAccountForm }],
      enabled: syncGroup.enabled ?? true,
    };
  }

  function buildSyncGroupPayload(
    groupsByChannel: Record<number, RateSnapshot[]> = sourceGroupsByChannel,
  ) {
    const sortedAccounts = sortSyncAccountRows(
      syncGroupForm.accounts,
      groupsByChannel,
      syncGroupForm.rate_sort_direction,
      channels.data ?? [],
    );
    return {
      ...syncGroupForm,
      target_id: selectedTargetID ?? syncGroupForm.target_id,
      model_limits:
        syncGroupForm.model_limits_mode === "custom"
          ? normalizeModelInput(syncGroupForm.model_limits)
          : "",
      accounts: sortedAccounts.map(({ account }) => ({
        ...account,
        source_group_id: account.source_group_id
          ? Number(account.source_group_id)
          : null,
        source_group_name: account.source_group_name.trim(),
        proxy_id: account.proxy_id ? Number(account.proxy_id) : null,
        test_model: account.test_model.trim(),
        health_test_model: account.health_test_model.trim(),
      })),
    };
  }

  async function saveSyncGroup() {
    const targetID = selectedTargetID ?? syncGroupForm.target_id;
    setBusy("sync-group");
    try {
      const missingChannelIndex = syncGroupForm.accounts.findIndex(
        (account) => !account.source_channel_id,
      );
      if (missingChannelIndex >= 0) {
        toast.error(`同步账号${missingChannelIndex + 1}未选择源渠道`);
        return;
      }
      const incompatibleGroupIndex = syncGroupForm.accounts.findIndex(
        (account) => {
          if (!account.source_channel_id) return false;
          const selected = selectedSourceGroup(
            account,
            sourceGroupsByChannel[account.source_channel_id] ?? [],
          );
          return Boolean(
            selected &&
              !sourceGroupSupportsPlatform(selected, syncGroupForm.platform),
          );
        },
      );
      if (incompatibleGroupIndex >= 0) {
        toast.error(
          `同步账号${incompatibleGroupIndex + 1}的源分组不支持${platformLabel(syncGroupForm.platform)}`,
        );
        return;
      }
      if (syncGroupForm.account_rate_protection_enabled) {
        if (syncGroupForm.account_rate_pause_threshold <= 0) {
          toast.error("账号倍率保护的暂停阈值必须大于 0");
          return;
        }
        if (
          syncGroupForm.account_rate_resume_threshold < 0 ||
          syncGroupForm.account_rate_resume_threshold >=
            syncGroupForm.account_rate_pause_threshold
        ) {
          toast.error("恢复阈值必须小于暂停阈值");
          return;
        }
      }
      if (syncGroupForm.health_check_enabled) {
        if (syncGroupForm.health_first_token_threshold_ms <= 0) {
          toast.error("健康保护的首字延迟阈值必须大于 0");
          return;
        }
        if (syncGroupForm.health_failure_threshold <= 0) {
          toast.error("连续失败暂停次数必须大于 0");
          return;
        }
        if (syncGroupForm.health_recovery_threshold <= 0) {
          toast.error("连续成功恢复次数必须大于 0");
          return;
        }
      }
      if (syncGroupForm.target_group_rate_adjustment_enabled) {
        const averageRule =
          syncGroupForm.target_group_rate_average_threshold > 0;
        const shareRule =
          syncGroupForm.target_group_rate_high_threshold > 0 &&
          syncGroupForm.target_group_rate_high_percentage > 0 &&
          syncGroupForm.target_group_rate_high_percentage <= 100;
        if (!averageRule && !shareRule) {
          toast.error("目标分组自动调价至少需要配置一种触发规则");
          return;
        }
        if (syncGroupForm.target_group_rate_adjusted_value <= 0) {
          toast.error("触发后的目标分组倍率必须大于 0");
          return;
        }
      }
      const path = syncGroupForm.id
        ? `/upstream-sync/sync-groups/${syncGroupForm.id}`
        : "/upstream-sync/sync-groups";
      const method = syncGroupForm.id ? "PUT" : "POST";
      await apiFetch(path, {
        method,
        body: JSON.stringify(buildSyncGroupPayload()),
      });
      setSyncGroupForm({ ...emptySyncGroupForm, target_id: targetID });
      setSyncGroupDialogOpen(false);
      await loadBase();
      if (targetID) await loadTargetGroups(targetID);
      toast.success("同步分组已保存");
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "保存同步分组失败");
    } finally {
      setBusy(null);
    }
  }

  async function applySyncGroup(syncGroup: UpstreamSyncGroup) {
    setBusy(`apply-${syncGroup.id}`);
    try {
      await apiFetch(`/upstream-sync/sync-groups/${syncGroup.id}/apply`, {
        method: "POST",
      });
      await loadBase();
      toast.success(`${syncGroup.name} 已应用`);
    } catch (err) {
      await loadBase();
      toast.error(err instanceof Error ? err.message : "应用失败");
    } finally {
      setBusy(null);
    }
  }

  async function checkSyncAccountHealth(
    syncGroup: UpstreamSyncGroup,
    account: UpstreamSyncAccount,
  ) {
    if (!account.id) {
      toast.error("请先保存并应用同步分组，再进行账号健康探测");
      return;
    }
    const key = `health-${syncGroup.id}-${account.id}`;
    setBusy(key);
    try {
      const health = await apiFetch<UpstreamSyncAccountHealth>(
        `/upstream-sync/sync-groups/${syncGroup.id}/accounts/${account.id}/health-check`,
        { method: "POST" },
      );
      setSyncGroupList((prev) =>
        prev.map((group) =>
          group.id !== syncGroup.id
            ? group
            : {
                ...group,
                accounts: group.accounts.map((item) =>
                  item.id === account.id ? { ...item, health } : item,
                ),
              },
        ),
      );
      toast.success(
        health.status === "healthy" ? "账号健康探测通过" : "账号健康探测已记录异常",
      );
      await loadBase();
    } catch (err) {
      await loadBase();
      toast.error(err instanceof Error ? err.message : "账号健康探测失败");
    } finally {
      setBusy(null);
    }
  }

  async function toggleSyncGroup(syncGroup: UpstreamSyncGroup) {
    const enabled = !syncGroup.enabled;
    setBusy(`toggle-${syncGroup.id}`);
    try {
      const updated = await apiFetch<UpstreamSyncGroup>(
        `/upstream-sync/sync-groups/${syncGroup.id}/${enabled ? "enable" : "disable"}`,
        { method: "POST" },
      );
      setSyncGroupList((prev) =>
        prev.map((item) => (item.id === updated.id ? updated : item)),
      );
      toast.success(
        `${syncGroup.display_name || syncGroup.name} 已${enabled ? "恢复" : "暂停"}自动同步`,
      );
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "更新自动同步状态失败");
    } finally {
      setBusy(null);
    }
  }

  async function deleteManaged(syncGroup: UpstreamSyncGroup) {
    const ok = await confirm({
      title: `删除 ${syncGroup.name} 的托管对象？`,
      description:
        "会删除目标 Sub2API 账号和源渠道 API Key，不会删除目标分组。",
      confirmLabel: "删除托管对象",
      destructive: true,
    });
    if (!ok) return;
    setBusy(`managed-${syncGroup.id}`);
    try {
      await apiFetch(
        `/upstream-sync/sync-groups/${syncGroup.id}/delete-managed`,
        {
          method: "POST",
        },
      );
      await loadBase();
      toast.success("托管对象已删除");
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "删除托管对象失败");
    } finally {
      setBusy(null);
    }
  }

  async function deleteSyncGroup(syncGroup: UpstreamSyncGroup) {
    const ok = await confirm({
      title: `删除同步分组 ${syncGroup.name}？`,
      description: "只删除本地同步分组，不会自动删除远端托管对象。",
      confirmLabel: "删除同步分组",
      destructive: true,
    });
    if (!ok) return;
    setBusy(`sync-group-delete-${syncGroup.id}`);
    try {
      await apiFetch(`/upstream-sync/sync-groups/${syncGroup.id}`, {
        method: "DELETE",
      });
      await loadBase();
      toast.success("同步分组已删除");
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "删除同步分组失败");
    } finally {
      setBusy(null);
    }
  }

  function loadLogs(syncGroup: UpstreamSyncGroup) {
    setLogs([]);
    setLogMeta({ total: 0, pages: 1 });
    setLogError(null);
    setLogPage(1);
    setLogSyncGroupID(syncGroup.id);
  }

  function loadMoreLogs() {
    if (logLoading || logPage >= logMeta.pages) return;
    setLogPage((prev) => prev + 1);
  }

  function toggleTargetGroup(id: number, checked: boolean) {
    setSyncGroupForm((prev) => ({
      ...prev,
      target_group_ids: checked
        ? [...prev.target_group_ids, id]
        : prev.target_group_ids.filter((item) => item !== id),
    }));
  }

  if (loading) {
    return (
      <p className="text-sm text-muted-foreground">上游动态同步加载中...</p>
    );
  }

  return (
    <div className="space-y-5">
      <Panel
        title="Sub2API 上游列表"
        description="主列表只展示可写入的 Sub2API 上游；点击分组管理后在对应卡片内维护同步分组。"
        action={
          <Button
            size="sm"
            variant="outline"
            onClick={() => openTargetDialog()}
          >
            <Plus className="size-3.5" />
            新增上游
          </Button>
        }
      >
        {targets.length === 0 ? (
          <EmptyBox text="还没有 Sub2API 上游配置。" />
        ) : (
          <div className="space-y-3">
            {targets.map((target) => {
              const syncGroupCount = syncGroupList.filter(
                (syncGroup) => syncGroup.target_id === target.id,
              ).length;
              const isGroupOpen = selectedTargetID === target.id;
              return (
                <div
                  key={target.id}
                  className="ops-target-card border border-border bg-background/80 p-4 sm:p-5"
                >
                  <div className="flex flex-col gap-3 xl:flex-row xl:items-start xl:justify-between">
                    <div className="min-w-0 space-y-1">
                      <div className="flex flex-wrap items-center gap-2">
                        <p className="truncate text-sm font-semibold text-foreground">
                          {target.name}
                        </p>
                        <StatusBadge
                          status={target.enabled ? "enabled" : "disabled"}
                        />
                        {target.last_check_status ? (
                          <StatusBadge status={target.last_check_status} />
                        ) : null}
                        <Badge
                          variant="outline"
                          className="border-border bg-muted/40"
                        >
                          {syncGroupCount} 个同步分组
                        </Badge>
                      </div>
                      <p className="break-all text-xs text-muted-foreground">
                        {target.base_url}
                      </p>
                      <p
                        className={cn(
                          "text-xs",
                          target.last_check_error
                            ? "text-destructive"
                            : "text-muted-foreground",
                        )}
                      >
                        {target.last_check_error
                          ? target.last_check_error
                          : target.last_check_at
                            ? `上次检测 ${relativeTime(target.last_check_at)}`
                            : "尚未检测"}
                      </p>
                    </div>
                    <div className="flex w-full items-center gap-2 xl:w-auto xl:justify-end">
                      <Button
                        size="sm"
                        variant={isGroupOpen ? "default" : "outline"}
                        className="h-8 flex-1 px-3 xl:flex-none"
                        onClick={() => openGroupManagement(target)}
                        aria-expanded={isGroupOpen}
                      >
                        <ListTree className="size-3.5" />
                        {isGroupOpen ? "收起分组" : "分组管理"}
                      </Button>
                      <Button
                        size="sm"
                        variant="outline"
                        className="h-8 px-3"
                        onClick={() => syncTargetGroups(target)}
                        disabled={busy === `groups-${target.id}`}
                      >
                        <RefreshCw className="size-3.5" />
                        同步分组
                      </Button>
                      <DropdownMenu>
                        <DropdownMenuTrigger asChild>
                          <Button
                            size="icon-sm"
                            variant="outline"
                            aria-label="上游操作"
                          >
                            <MoreHorizontal className="size-4" />
                          </Button>
                        </DropdownMenuTrigger>
                        <DropdownMenuContent align="end" className="w-44">
                          <DropdownMenuItem
                            onSelect={() => checkTarget(target)}
                            disabled={busy === `check-${target.id}`}
                          >
                            <CheckCircle2 className="size-4" />
                            检测连接
                          </DropdownMenuItem>
                          <DropdownMenuItem
                            onSelect={() => openTargetDialog(target)}
                          >
                            <PencilLine className="size-4" />
                            编辑上游
                          </DropdownMenuItem>
                          <DropdownMenuSeparator />
                          <DropdownMenuItem
                            variant="destructive"
                            onSelect={() => deleteTarget(target)}
                            disabled={busy === `delete-target-${target.id}`}
                          >
                            <Trash2 className="size-4" />
                            删除上游
                          </DropdownMenuItem>
                        </DropdownMenuContent>
                      </DropdownMenu>
                    </div>
                  </div>
                  {isGroupOpen ? (
                    <div className="mt-4 border-t border-border pt-4">
                      <SyncGroupList
                        syncGroups={targetSyncGroups}
                        busy={busy}
                        onAdd={() => openNewSyncGroupDialog(target.id)}
                        onRefresh={() => refreshSyncGroups(target)}
                        refreshBusy={busy === `sync-groups-refresh-${target.id}`}
                        onApply={applySyncGroup}
                        onCheckHealth={checkSyncAccountHealth}
                        onToggleEnabled={toggleSyncGroup}
                        onLogs={loadLogs}
                        onEdit={openEditSyncGroupDialog}
                        onDeleteManaged={deleteManaged}
                        onDelete={deleteSyncGroup}
                      />
                    </div>
                  ) : null}
                </div>
              );
            })}
          </div>
        )}
      </Panel>

      <Dialog
        open={logSyncGroupID != null}
        onOpenChange={(open) => {
          if (!open) {
            setLogSyncGroupID(null);
            setLogs([]);
            setLogPage(1);
            setLogMeta({ total: 0, pages: 1 });
            setLogError(null);
          }
        }}
      >
        <DialogContent className="max-h-[85vh] overflow-hidden sm:max-w-3xl">
          <DialogHeader>
            <DialogTitle>同步日志</DialogTitle>
            <DialogDescription>
              {activeLogSyncGroup
                ? `${activeLogSyncGroup.display_name || activeLogSyncGroup.name} 执行记录。`
                : "当前同步分组执行记录。"}
            </DialogDescription>
          </DialogHeader>
          <div
            className="max-h-[60vh] overflow-y-auto overscroll-contain rounded-md border border-border"
            onScroll={(e) => {
              const target = e.target as HTMLElement;
              if (
                target.scrollTop + target.clientHeight >=
                target.scrollHeight - 32
              ) {
                loadMoreLogs();
              }
            }}
          >
            <div className="divide-y divide-border">
              {logs.map((log) => (
                <div key={log.id} className="bg-background px-4 py-3">
                  <div className="mb-2 flex flex-wrap items-center justify-between gap-2">
                    <div className="flex items-center gap-2">
                      <StatusBadge status={log.success ? "ok" : "failed"} />
                      <span className="text-sm font-medium">
                        {syncLogActionLabel(log.action)}
                      </span>
                    </div>
                    <span className="text-xs text-muted-foreground">
                      {relativeTime(log.created_at)}
                    </span>
                  </div>
                  <pre className="max-h-72 overflow-auto whitespace-pre-wrap break-words rounded-md bg-muted/30 px-3 py-2 text-xs leading-5 text-muted-foreground">
                    {log.message || "—"}
                  </pre>
                </div>
              ))}
              {logLoading && logs.length === 0 ? (
                <div className="px-4 py-6 text-sm text-muted-foreground">
                  加载中…
                </div>
              ) : null}
              {!logLoading && logs.length === 0 ? (
                <div className="px-4 py-6 text-sm text-muted-foreground">
                  暂无执行日志。
                </div>
              ) : null}
              {logLoading && logs.length > 0 ? (
                <div className="px-4 py-3 text-xs text-muted-foreground">
                  加载更多中…
                </div>
              ) : null}
            </div>
          </div>
          {logError ? <p className="text-sm text-danger">{logError}</p> : null}
          <div className="flex flex-col gap-2 sm:flex-row sm:items-center sm:justify-between">
            <span className="text-xs text-muted-foreground">
              {logMeta.total > 0
                ? `已加载 ${logs.length} / ${logMeta.total} 条`
                : ""}
            </span>
            <Button
              variant="outline"
              size="sm"
              disabled={logLoading || logPage >= logMeta.pages}
              onClick={loadMoreLogs}
            >
              {logLoading && logPage > 1 ? "加载中…" : "查看更多"}
            </Button>
          </div>
        </DialogContent>
      </Dialog>

      <Dialog
        open={syncGroupDialogOpen}
        onOpenChange={(open) => {
          setSyncGroupDialogOpen(open);
          if (!open) {
            setSyncGroupForm({
              ...emptySyncGroupForm,
              target_id: selectedTargetID ?? 0,
            });
          }
        }}
      >
        <DialogContent className="flex max-h-[calc(100dvh-1rem)] w-[calc(100vw-1rem)] max-w-[calc(100vw-1rem)] flex-col overflow-hidden p-3 sm:w-[calc(100vw-2rem)] sm:max-w-none sm:p-6 xl:w-[1280px] 2xl:w-[1440px]">
          <DialogHeader className="shrink-0 pr-8 text-left">
            <DialogTitle>
              {syncGroupForm.id ? "编辑同步分组" : "新增同步分组"}
            </DialogTitle>
            <DialogDescription className="text-xs leading-5 sm:text-sm">
              同步分组配置在上方，同步账号在下方，可添加多条账号。
            </DialogDescription>
          </DialogHeader>
          <SyncGroupFormView
            syncGroupForm={syncGroupForm}
            sourceGroupsByChannel={sourceGroupsByChannel}
            targetGroups={targetGroups}
            targetProxies={targetProxies}
            channels={channels.data ?? []}
            busy={busy}
            onChange={setSyncGroupForm}
            onSave={saveSyncGroup}
            onCancel={() => setSyncGroupDialogOpen(false)}
            onToggleTargetGroup={toggleTargetGroup}
            onLoadSourceGroups={loadSourceGroups}
          />
        </DialogContent>
      </Dialog>

      <Dialog
        open={targetDialogOpen}
        onOpenChange={(open) => {
          setTargetDialogOpen(open);
          if (!open) setTargetForm(emptyTargetForm);
        }}
      >
        <DialogContent>
          <DialogHeader>
            <DialogTitle>
              {targetForm.id ? "编辑 Sub2API 上游" : "新增 Sub2API 上游"}
            </DialogTitle>
            <DialogDescription>
              配置可写入的目标 Sub2API 管理端；管理密钥留空则保留原值。
            </DialogDescription>
          </DialogHeader>
          <div className="space-y-4">
            <Field label="名称">
              <Input
                value={targetForm.name}
                onChange={(e) =>
                  setTargetForm((prev) => ({ ...prev, name: e.target.value }))
                }
              />
            </Field>
            <Field label="管理端地址">
              <Input
                value={targetForm.base_url}
                placeholder="http://localhost:8080"
                onChange={(e) =>
                  setTargetForm((prev) => ({
                    ...prev,
                    base_url: e.target.value,
                  }))
                }
              />
            </Field>
            <Field label="管理 API Key">
              <Input
                value={targetForm.admin_api_key}
                placeholder={
                  targetForm.id ? "留空则保留原值" : "Sub2API 管理 API Key"
                }
                onChange={(e) =>
                  setTargetForm((prev) => ({
                    ...prev,
                    admin_api_key: e.target.value,
                  }))
                }
              />
            </Field>
            <SwitchLine
              id="target-enabled"
              label="启用上游"
              description="禁用后同步分组应用会跳过该上游。"
              checked={targetForm.enabled}
              onCheckedChange={(checked) =>
                setTargetForm((prev) => ({ ...prev, enabled: checked }))
              }
            />
          </div>
          <DialogFooter>
            <Button
              variant="outline"
              onClick={() => setTargetDialogOpen(false)}
            >
              取消编辑
            </Button>
            <Button onClick={saveTarget} disabled={busy === "target"}>
              保存上游
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {dialog}
    </div>
  );
}

function SyncGroupList({
  syncGroups,
  busy,
  onAdd,
  onRefresh,
  refreshBusy,
  onApply,
  onCheckHealth,
  onToggleEnabled,
  onLogs,
  onEdit,
  onDeleteManaged,
  onDelete,
}: {
  syncGroups: UpstreamSyncGroup[];
  busy: string | null;
  onAdd: () => void;
  onRefresh: () => void;
  refreshBusy: boolean;
  onApply: (syncGroup: UpstreamSyncGroup) => void;
  onCheckHealth: (syncGroup: UpstreamSyncGroup, account: UpstreamSyncAccount) => void;
  onToggleEnabled: (syncGroup: UpstreamSyncGroup) => void;
  onLogs: (syncGroup: UpstreamSyncGroup) => void;
  onEdit: (syncGroup: UpstreamSyncGroup) => void;
  onDeleteManaged: (syncGroup: UpstreamSyncGroup) => void;
  onDelete: (syncGroup: UpstreamSyncGroup) => void;
}) {
  return (
    <div className="space-y-3">
      <div className="flex flex-col gap-3 sm:flex-row sm:items-start sm:justify-between">
        <div className="space-y-1">
          <p className="text-sm font-semibold text-foreground">同步分组</p>
          <p className="text-xs text-muted-foreground">
            保存同步分组不会写远端，点击应用才会创建或更新托管对象。
          </p>
        </div>
        <div className="flex gap-2">
          <Button
            size="sm"
            variant="outline"
            onClick={onRefresh}
            disabled={refreshBusy}
          >
            <RefreshCw
              className={cn("size-3.5", refreshBusy && "animate-spin")}
            />
            刷新
          </Button>
          <Button size="sm" onClick={onAdd}>
            <Plus className="size-3.5" />
            新增分组
          </Button>
        </div>
      </div>
      {syncGroups.length === 0 ? (
        <EmptyBox text="该 Sub2API 上游还没有同步分组。" />
      ) : (
        <div className="space-y-3">
          {syncGroups.map((syncGroup) => {
            const isApplying = busy === `apply-${syncGroup.id}`;
            const isToggling = busy === `toggle-${syncGroup.id}`;
            return (
              <div
                key={syncGroup.id}
                className="ops-sync-group-card border border-border bg-background/80 p-3 sm:p-4"
              >
                <div className="grid gap-4 xl:grid-cols-[minmax(0,1fr)_auto] xl:items-start">
                  <div className="min-w-0 space-y-1">
                    <div className="flex flex-wrap items-center gap-2">
                      <p className="truncate text-sm font-semibold">
                        {syncGroup.display_name || syncGroup.name}
                      </p>
                      <StatusBadge
                        status={
                          syncGroup.enabled ? "cron_enabled" : "cron_disabled"
                        }
                      />
                      {syncGroup.apply_status ? (
                        <StatusBadge status={syncGroup.apply_status} />
                      ) : null}
                    </div>
                    <p className="text-xs text-muted-foreground">
                      同步名称：{syncGroup.name} · 同步账号{" "}
                      {syncGroup.accounts?.length ?? 0} 个 · 目标分组{" "}
                      {syncGroup.target_group_ids.length} 个
                    </p>
                    {syncGroup.apply_error ? (
                      <ApplyMessageBox message={syncGroup.apply_error} />
                    ) : (
                      <p className="text-xs text-muted-foreground">
                        {syncGroup.last_applied_at
                          ? `最近应用 ${relativeTime(syncGroup.last_applied_at)}`
                          : "尚未应用"}
                      </p>
                    )}
                    <SyncAccountHealthOverview
                      syncGroup={syncGroup}
                      busy={busy}
                      onCheckHealth={onCheckHealth}
                    />
                  </div>
                  <div className="flex w-full items-center gap-2 xl:w-auto xl:justify-end">
                    <Button
                      size="sm"
                      variant="outline"
                      onClick={() => onToggleEnabled(syncGroup)}
                      disabled={isToggling}
                      className="h-8 min-w-28 flex-1 px-3 xl:flex-none"
                    >
                      {syncGroup.enabled ? (
                        <Pause className="size-3.5" />
                      ) : (
                        <Play className="size-3.5" />
                      )}
                      {syncGroup.enabled ? "暂停同步" : "恢复同步"}
                    </Button>
                    <Button
                      size="sm"
                      variant="outline"
                      onClick={() => onApply(syncGroup)}
                      disabled={isApplying}
                      className={cn(
                        "relative h-8 flex-1 overflow-hidden px-3 xl:flex-none",
                        isApplying &&
                          "animate-pulse border-primary/50 bg-primary/10 text-primary shadow-[0_0_0_1px_hsl(var(--primary)/0.12)]",
                      )}
                    >
                      {isApplying ? (
                        <RefreshCw className="size-3.5 animate-spin" />
                      ) : (
                        <Play className="size-3.5" />
                      )}
                      {isApplying ? "应用中" : "应用"}
                    </Button>
                    <Button
                      size="sm"
                      variant="outline"
                      className="h-8 px-3"
                      onClick={() => onLogs(syncGroup)}
                    >
                      日志
                    </Button>
                    <DropdownMenu>
                      <DropdownMenuTrigger asChild>
                        <Button
                          size="icon-sm"
                          variant="outline"
                          aria-label="同步分组操作"
                        >
                          <MoreHorizontal className="size-4" />
                        </Button>
                      </DropdownMenuTrigger>
                      <DropdownMenuContent align="end" className="w-44">
                        <DropdownMenuItem onSelect={() => onEdit(syncGroup)}>
                          <PencilLine className="size-4" />
                          编辑分组
                        </DropdownMenuItem>
                        <DropdownMenuSeparator />
                        <DropdownMenuItem
                          variant="destructive"
                          onSelect={() => onDeleteManaged(syncGroup)}
                          disabled={busy === `managed-${syncGroup.id}`}
                        >
                          <Trash2 className="size-4" />
                          删除托管对象
                        </DropdownMenuItem>
                        <DropdownMenuItem
                          variant="destructive"
                          onSelect={() => onDelete(syncGroup)}
                          disabled={busy === `sync-group-delete-${syncGroup.id}`}
                        >
                          <Trash2 className="size-4" />
                          删除同步分组
                        </DropdownMenuItem>
                      </DropdownMenuContent>
                    </DropdownMenu>
                  </div>
                </div>
              </div>
            );
          })}
        </div>
      )}
    </div>
  );
}

function SyncAccountHealthOverview({
  syncGroup,
  busy,
  onCheckHealth,
}: {
  syncGroup: UpstreamSyncGroup;
  busy: string | null;
  onCheckHealth: (syncGroup: UpstreamSyncGroup, account: UpstreamSyncAccount) => void;
}) {
  const accounts = syncGroup.accounts ?? [];
  if (accounts.length === 0) return null;

  return (
    <div className="ops-health-overview mt-3 space-y-1.5 border border-border/70 bg-muted/15 p-2.5">
      <p className="text-[11px] font-medium text-muted-foreground">账号健康状态</p>
      {accounts.map((account, index) => {
        const health = account.health;
        const modeDisabled = account.health_check_mode === "disabled";
        const enabled = syncGroup.health_check_enabled && !modeDisabled;
        const busyKey = `health-${syncGroup.id}-${account.id}`;
        const probing = busy === busyKey;
        const label = modeDisabled
          ? "账号已排除"
          : !syncGroup.health_check_enabled
            ? "分组未启用"
            : health?.paused
              ? "健康暂停"
              : health?.status === "healthy"
                ? "健康"
                : health?.status === "unhealthy"
                  ? "异常"
                  : "未检测";
        const tone = health?.paused || health?.status === "unhealthy"
          ? "border-destructive/30 bg-destructive/10 text-destructive"
          : health?.status === "healthy"
            ? "border-emerald-500/30 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300"
            : "border-border bg-background text-muted-foreground";
        const accountSourceLabel = [
          account.source_channel_name || `渠道 ${account.source_channel_id}`,
          account.source_group_display_name || account.source_group_name || "未绑定分组",
          `倍率 ${formatRatio(account.effective_rate_multiplier ?? 1)}`,
        ].join(" · ");
        const isUpstreamStatus = health?.last_check_source === "upstream_status";
        const facts = [
          health?.last_model ? health.last_model : account.health_test_model || "自动模型",
          health?.last_first_token_latency_ms != null
            ? `${isUpstreamStatus ? "上游延迟" : "首字"} ${health.last_first_token_latency_ms}ms`
            : null,
          health?.last_total_latency_ms != null
            ? `总 ${health.last_total_latency_ms}ms`
            : null,
          health
            ? `失败 ${health.failure_streak} / 成功 ${health.success_streak}`
            : null,
          isUpstreamStatus && health?.last_upstream_monitor_name
            ? `状态源 ${health.last_upstream_monitor_name}`
            : null,
          isUpstreamStatus && health?.last_upstream_checked_at
            ? `上游检测 ${relativeTime(health.last_upstream_checked_at)}`
            : health?.last_checked_at
              ? relativeTime(health.last_checked_at)
              : null,
        ].filter(Boolean);
        return (
          <div
            key={account.id ?? index}
            className="flex flex-col gap-2 rounded-md bg-background/70 px-2 py-2 sm:flex-row sm:items-center"
          >
            <div className="min-w-0 flex-1">
              <div className="flex flex-wrap items-center gap-1.5">
                <span className="text-xs font-medium" title={accountSourceLabel}>
                  {accountSourceLabel}
                </span>
                <Badge variant="outline" className={cn("h-5 px-1.5 text-[10px]", tone)}>
                  {label}
                </Badge>
                {health?.scheduling_pending ? (
                  <Badge variant="outline" className="h-5 border-amber-500/30 bg-amber-500/10 px-1.5 text-[10px] text-amber-700 dark:text-amber-300">
                    调度待重试
                  </Badge>
                ) : null}
              </div>
              <p className="mt-1 truncate text-[11px] text-muted-foreground" title={facts.join(" · ")}>
                {facts.length > 0 ? facts.join(" · ") : "尚未执行健康检测"}
              </p>
              {health?.last_error || health?.last_scheduling_error ? (
                <p className="mt-1 line-clamp-2 text-[11px] text-destructive">
                  {health?.last_error || health?.last_scheduling_error}
                </p>
              ) : null}
            </div>
            <Button
              size="sm"
              variant="outline"
              className="h-7 shrink-0 px-2 text-xs"
              onClick={() => onCheckHealth(syncGroup, account)}
              disabled={!account.id || probing || (!enabled && !account.id)}
              title={enabled ? "立即执行真实模型探测" : "立即探测并记录结果；当前不会自动调整调度"}
            >
              <RefreshCw className={cn("size-3", probing && "animate-spin")} />
              {probing ? "检测中" : "立即检测"}
            </Button>
          </div>
        );
      })}
    </div>
  );
}

function SyncGroupFormView({
  syncGroupForm,
  sourceGroupsByChannel,
  targetGroups,
  targetProxies,
  channels,
  busy,
  onChange,
  onSave,
  onCancel,
  onToggleTargetGroup,
  onLoadSourceGroups,
}: {
  syncGroupForm: SyncGroupForm;
  sourceGroupsByChannel: Record<number, RateSnapshot[]>;
  targetGroups: UpstreamSyncTargetGroup[];
  targetProxies: UpstreamSyncTargetProxy[];
  channels: Channel[];
  busy: string | null;
  onChange: React.Dispatch<React.SetStateAction<SyncGroupForm>>;
  onSave: () => void;
  onCancel: () => void;
  onToggleTargetGroup: (id: number, checked: boolean) => void;
  onLoadSourceGroups: (channelID: number) => void;
}) {
  const filteredTargetGroups = useMemo(() => {
    const direction = syncGroupForm.rate_sort_direction === "desc" ? -1 : 1;
    return targetGroups
      .filter(
        (group) =>
          normalizePlatform(group.platform) ===
          normalizePlatform(syncGroupForm.platform),
      )
      .sort((a, b) => {
        const diff = (a.ratio - b.ratio) * direction;
        return diff === 0 ? a.id - b.id : diff;
      });
  }, [targetGroups, syncGroupForm.platform, syncGroupForm.rate_sort_direction]);
  const sortedAccountRows = useMemo(
    () =>
      sortSyncAccountRows(
        syncGroupForm.accounts,
        sourceGroupsByChannel,
        syncGroupForm.rate_sort_direction,
        channels,
      ),
    [
      channels,
      sourceGroupsByChannel,
      syncGroupForm.accounts,
      syncGroupForm.rate_sort_direction,
    ],
  );
  const testModelOptions = useMemo(
    () => splitModelInput(syncGroupForm.model_limits),
    [syncGroupForm.model_limits],
  );
  const [sourceModelsByRow, setSourceModelsByRow] = useState<
    Record<number, string[]>
  >({});
  const [sourceModelsLoadingByRow, setSourceModelsLoadingByRow] = useState<
    Record<number, boolean>
  >({});
  const sourceModelRequestSeq = useRef<Record<number, number>>({});
  // 同一渠道 / 源分组 / 平台的模型列表对所有账号相同；按来源缓存并合并进行中的
  // 请求，避免打开多账号同步分组时重复打上游 /models。
  const sourceModelsCache = useRef<Record<string, string[]>>({});
  const sourceModelInflight = useRef<Record<string, Promise<string[]>>>({});
  const [batchModelsBusy, setBatchModelsBusy] = useState(false);

  const sourceModelSourcesKey = useMemo(
    () =>
      [
        normalizePlatform(syncGroupForm.platform),
        ...syncGroupForm.accounts.map((account) =>
          [
            account.source_channel_id,
            account.source_group_id,
            account.source_group_name.trim().toLowerCase(),
          ].join(":"),
        ),
      ].join("|"),
    [syncGroupForm.accounts, syncGroupForm.platform],
  );

  useEffect(() => {
    onChange((prev) => {
      const accounts = prev.accounts.map((account) =>
        accountForPlatform(
          account,
          prev.platform,
          sourceGroupsByChannel,
        ),
      );
      return accounts.every((account, index) => account === prev.accounts[index])
        ? prev
        : { ...prev, accounts };
    });
  }, [onChange, sourceGroupsByChannel, syncGroupForm.platform]);

  useEffect(() => {
    syncGroupForm.accounts.forEach((account, index) => {
      if (account.source_channel_id) {
        void loadSourceModels(index, syncGroupForm.platform, account);
      }
    });
  }, [sourceModelSourcesKey]);

  function updateAccount(index: number, patch: Partial<SyncAccountForm>) {
    onChange((prev) => ({
      ...prev,
      accounts: prev.accounts.map((item, i) =>
        i === index ? { ...item, ...patch } : item,
      ),
    }));
  }

  function addAccount() {
    onChange((prev) => ({
      ...prev,
      accounts: [...prev.accounts, { ...emptySyncAccountForm }],
    }));
  }

  function removeAccount(index: number) {
    if (syncGroupForm.accounts.length <= 1) return;
    const nextAccounts = syncGroupForm.accounts.filter((_, i) => i !== index);
    onChange((prev) => ({
      ...prev,
      accounts: nextAccounts,
    }));
    setSourceModelsByRow({});
    setSourceModelsLoadingByRow({});
    // Row indexes can shift after removal; invalidate every in-flight request
    // before the remaining rows start loading under their new indexes.
    for (const key of Object.keys(sourceModelRequestSeq.current)) {
      const row = Number(key);
      sourceModelRequestSeq.current[row] =
        (sourceModelRequestSeq.current[row] ?? 0) + 1;
    }
    nextAccounts.forEach((account, nextIndex) => {
      if (account.source_channel_id) {
        void loadSourceModels(nextIndex, syncGroupForm.platform, account);
      }
    });
  }

  function sourceGroupsFor(account: SyncAccountForm) {
    if (!account.source_channel_id) return [];
    return (sourceGroupsByChannel[account.source_channel_id] ?? []).filter(
      (group) => sourceGroupSupportsPlatform(group, syncGroupForm.platform),
    );
  }

  function sourceModelCacheKey(platform: string, account: SyncAccountForm) {
    return [
      normalizePlatform(platform),
      account.source_channel_id || 0,
      account.source_group_id ? `id:${account.source_group_id}` : "",
      account.source_group_name.trim().toLowerCase(),
    ].join("|");
  }

  async function loadSourceModels(
    index: number,
    platform: string,
    account: SyncAccountForm,
    options: { force?: boolean; silent?: boolean } = {},
  ): Promise<string[]> {
    const requestID =
      (sourceModelRequestSeq.current[index] ?? 0) + 1;
    sourceModelRequestSeq.current[index] = requestID;
    if (!account.source_channel_id) {
      setSourceModelsByRow((prev) => {
        const next = { ...prev };
        delete next[index];
        return next;
      });
      setSourceModelsLoadingByRow((prev) => ({
        ...prev,
        [index]: false,
      }));
      return [];
    }
    const cacheKey = sourceModelCacheKey(platform, account);
    const cached = sourceModelsCache.current[cacheKey];
    if (!options.force && cached) {
      setSourceModelsByRow((prev) => ({ ...prev, [index]: cached }));
      setSourceModelsLoadingByRow((prev) => ({ ...prev, [index]: false }));
      return cached;
    }
    const params = new URLSearchParams({
      channel_id: String(account.source_channel_id),
      platform,
    });
    if (account.id) params.set("sync_account_id", String(account.id));
    if (account.source_group_id) {
      params.set("source_group_id", account.source_group_id);
    }
    if (account.source_group_name.trim()) {
      params.set("source_group_name", account.source_group_name.trim());
    }
    setSourceModelsByRow((prev) => {
      if (!(index in prev)) return prev;
      const next = { ...prev };
      delete next[index];
      return next;
    });
    setSourceModelsLoadingByRow((prev) => ({ ...prev, [index]: true }));
    try {
      let request = sourceModelInflight.current[cacheKey];
      if (!request) {
        request = apiFetch<string[]>(
          `/upstream-sync/source-models?${params.toString()}`,
        ).then((list) => {
          const models = uniqueModels(list);
          sourceModelsCache.current[cacheKey] = models;
          return models;
        });
        sourceModelInflight.current[cacheKey] = request;
      }
      const list = await request;
      if (sourceModelRequestSeq.current[index] !== requestID) return list;
      setSourceModelsByRow((prev) => ({
        ...prev,
        [index]: list,
      }));
      return list;
    } catch (err) {
      if (sourceModelRequestSeq.current[index] !== requestID) return [];
      setSourceModelsByRow((prev) => {
        const next = { ...prev };
        delete next[index];
        return next;
      });
      if (!options.silent) {
        toast.error(err instanceof Error ? err.message : "加载模型失败");
      }
      throw err;
    } finally {
      delete sourceModelInflight.current[cacheKey];
      if (sourceModelRequestSeq.current[index] === requestID) {
        setSourceModelsLoadingByRow((prev) => ({
          ...prev,
          [index]: false,
        }));
      }
    }
  }

  async function refreshAllSourceModels(lockWhitelist = false) {
    const accounts = [...syncGroupForm.accounts];
    if (accounts.length === 0) return;
    setBatchModelsBusy(true);
    try {
      const results = await Promise.all(
        accounts.map(async (account, index) => {
          try {
            const models = await loadSourceModels(index, syncGroupForm.platform, account, {
              force: true,
              silent: true,
            });
            return { index, models, error: "" };
          } catch (err) {
            return {
              index,
              models: [],
              error: err instanceof Error ? err.message : "加载模型失败",
            };
          }
        }),
      );
      const failures = results.filter((result) => result.error);
      if (lockWhitelist) {
        onChange((prev) => ({
          ...prev,
          accounts: prev.accounts.map((account, index) => {
            const result = results[index];
            // 请求期间来源被编辑时，不把旧来源的模型错误写到新来源上。
            if (
              !result ||
              result.models.length === 0 ||
              sourceModelCacheKey(syncGroupForm.platform, account) !==
                sourceModelCacheKey(syncGroupForm.platform, accounts[index])
            ) {
              return account;
            }
            return { ...account, model_whitelist: result.models };
          }),
        }));
      }
      if (failures.length > 0) {
        toast.error(`${failures.length} 个账号的模型未能获取，其余结果已保留`);
      } else {
        toast.success(lockWhitelist ? "已按各账号上游模型批量锁定白名单" : "已刷新全部账号模型");
      }
    } finally {
      setBatchModelsBusy(false);
    }
  }

  function followAllUpstreamModels() {
    onChange((prev) => ({
      ...prev,
      accounts: prev.accounts.map((account) => ({
        ...account,
        model_whitelist: [],
      })),
    }));
    toast.success("全部账号将跟随各自上游模型");
  }

  return (
    <div className="ops-sync-form min-h-0 flex-1 space-y-4 overflow-y-auto pr-1 sm:space-y-5 sm:pr-2">
      <section className="rounded-lg border border-border bg-background/80 p-3">
        <div className="mb-3 flex flex-col gap-2 sm:flex-row sm:items-center sm:justify-between">
          <p className="text-sm font-semibold text-foreground">同步分组</p>
          <div className="flex items-center gap-2">
            <Label className="text-xs text-muted-foreground">倍率排序</Label>
            <Select
              value={syncGroupForm.rate_sort_direction}
              onValueChange={(value) =>
                onChange((prev) => ({
                  ...prev,
                  rate_sort_direction: value as "asc" | "desc",
                }))
              }
            >
              <SelectTrigger className="h-8 w-28">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="asc">倍率升序</SelectItem>
                <SelectItem value="desc">倍率降序</SelectItem>
              </SelectContent>
            </Select>
          </div>
        </div>
        <div className="space-y-3">
          <div className="grid gap-3 md:grid-cols-4">
            <Field label="分组名称">
              <Input
                className="h-8"
                value={syncGroupForm.display_name}
                onChange={(e) =>
                  onChange((prev) => ({
                    ...prev,
                    display_name: e.target.value,
                  }))
                }
              />
            </Field>
            <Field label="分组模板名称">
              <Input
                className="h-8"
                value={syncGroupForm.name_template}
                disabled={Boolean(syncGroupForm.id)}
                onChange={(e) =>
                  onChange((prev) => ({
                    ...prev,
                    name_template: e.target.value,
                  }))
                }
              />
            </Field>
            <Field label="平台">
              <Select
                value={normalizePlatform(syncGroupForm.platform)}
                disabled={Boolean(syncGroupForm.id)}
                onValueChange={(value) => {
                  const nextAccounts = syncGroupForm.accounts.map((account) =>
                    accountForPlatform(account, value, sourceGroupsByChannel),
                  );
                  onChange((prev) => ({
                    ...prev,
                    platform: value,
                    accounts: prev.accounts.map((account) =>
                      accountForPlatform(
                        account,
                        value,
                        sourceGroupsByChannel,
                      ),
                    ),
                    target_group_ids: prev.target_group_ids.filter((id) => {
                      const group = targetGroups.find((item) => item.id === id);
                      return normalizePlatform(group?.platform) === value;
                    }),
                  }));
                  nextAccounts.forEach((account, index) => {
                    if (account.source_channel_id) {
                      void loadSourceModels(index, value, account);
                    }
                  });
                }}
              >
                <SelectTrigger className="h-8 w-full">
                  <SelectValue placeholder="选择平台">
                    <span className="flex min-w-0 items-center gap-2">
                      <UpstreamPlatformIcon
                        platform={syncGroupForm.platform}
                        className="size-4"
                      />
                      <span className="truncate">
                        {platformLabel(syncGroupForm.platform)}
                      </span>
                    </span>
                  </SelectValue>
                </SelectTrigger>
                <SelectContent>
                  {syncPlatformOptions.map((platform) => {
                    return (
                      <SelectItem key={platform.value} value={platform.value}>
                        <span className="flex items-center gap-2">
                          <UpstreamPlatformIcon
                            platform={platform.value}
                            className="size-4"
                          />
                          {platform.label}
                        </span>
                      </SelectItem>
                    );
                  })}
                </SelectContent>
              </Select>
            </Field>
            <Field label="模型选择">
              <Select
                value={
                  syncGroupForm.model_limits_mode === "sync_upstream"
                    ? "__sync_upstream__"
                    : "__custom__"
                }
                onValueChange={(value) =>
                  onChange((prev) => ({
                    ...prev,
                    model_limits_mode:
                      value === "__sync_upstream__"
                        ? "sync_upstream"
                        : "custom",
                    model_limits: "",
                  }))
                }
              >
                <SelectTrigger className="h-8 w-full">
                  <SelectValue placeholder="选择模型" />
                </SelectTrigger>
                <SelectContent>
                  {modelOptions.map((model) => (
                    <SelectItem key={model.value} value={model.value}>
                      {model.label}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </Field>
          </div>

          {syncGroupForm.model_limits_mode === "custom" ? (
            <Field label="自定义模型">
              <Input
                className="h-8"
                value={syncGroupForm.model_limits}
                placeholder="多个模型用英文逗号分隔。"
                onChange={(e) =>
                  onChange((prev) => ({
                    ...prev,
                    model_limits: e.target.value,
                  }))
                }
                onBlur={(e) =>
                  onChange((prev) => ({
                    ...prev,
                    model_limits: normalizeModelInput(e.target.value),
                  }))
                }
              />
            </Field>
          ) : null}
          {syncGroupForm.model_limits_mode === "sync_upstream" &&
          syncGroupForm.model_limits ? (
            <Field label="已同步模型">
              <Input
                className="h-8"
                value={syncGroupForm.model_limits}
                disabled
              />
            </Field>
          ) : null}

          <Field label="目标分组">
            <div className="max-h-32 space-y-1 overflow-auto rounded-md border border-border bg-muted/20 p-2">
              {targetGroups.length === 0 ? (
                <p className="text-xs text-muted-foreground">
                  请先同步目标分组。
                </p>
              ) : filteredTargetGroups.length === 0 ? (
                <p className="text-xs text-muted-foreground">
                  当前平台没有可选目标分组。
                </p>
              ) : (
                filteredTargetGroups.map((group) => (
                  <label
                    key={group.id}
                    className={cn(
                      "flex items-center gap-2 rounded-md px-2 py-1 text-sm",
                      syncGroupForm.target_group_rate_adjustment_active
                        ? "cursor-not-allowed opacity-60"
                        : "cursor-pointer hover:bg-background",
                    )}
                  >
                    <Checkbox
                      checked={syncGroupForm.target_group_ids.includes(
                        group.id,
                      )}
                      onCheckedChange={(checked) =>
                        onToggleTargetGroup(group.id, checked === true)
                      }
                      disabled={syncGroupForm.target_group_rate_adjustment_active}
                    />
                    <span className="flex min-w-0 flex-1 items-center gap-1.5">
                      <UpstreamPlatformIcon
                        platform={group.platform}
                        className="size-3.5"
                      />
                      <span className="truncate">
                        {group.name} · {platformLabel(group.platform)} · 远端 ID{" "}
                        {group.remote_group_id} · 倍率 {formatRatio(group.ratio)}
                      </span>
                    </span>
                    <StatusBadge status={group.status || "active"} />
                  </label>
                ))
              )}
            </div>
          </Field>

          <div className="grid gap-2 md:grid-cols-3">
            <CompactSwitchLine
              id="sync-group-cron-enabled"
              label="自动同步"
              checked={syncGroupForm.enabled}
              onCheckedChange={(checked) =>
                onChange((prev) => ({ ...prev, enabled: checked }))
              }
            />
            <CompactSwitchLine
              id="pool-mode"
              label="池模式"
              checked={syncGroupForm.pool_mode_enabled}
              onCheckedChange={(checked) =>
                onChange((prev) => ({ ...prev, pool_mode_enabled: checked }))
              }
            />
            <CompactSwitchLine
              id="custom-errors"
              label="自定义错误码"
              checked={syncGroupForm.custom_error_codes_enabled}
              onCheckedChange={(checked) =>
                onChange((prev) => ({
                  ...prev,
                  custom_error_codes_enabled: checked,
                }))
              }
            />
          </div>

          <div className="grid gap-3 xl:grid-cols-3">
            <div className="space-y-3 rounded-lg border border-border/80 bg-muted/15 p-3">
              <CompactSwitchLine
                id="account-rate-protection"
                label="账号倍率保护"
                checked={syncGroupForm.account_rate_protection_enabled}
                onCheckedChange={(checked) =>
                  onChange((prev) => ({
                    ...prev,
                    account_rate_protection_enabled: checked,
                  }))
                }
              />
              <p className="text-xs leading-5 text-muted-foreground">
                超过暂停阈值时仅停止目标账号调度；回落到恢复阈值后自动恢复，不修改账号启用状态。
              </p>
              {syncGroupForm.account_rate_protection_enabled ? (
                <div className="grid gap-3 sm:grid-cols-2">
                  <Field label="暂停调度倍率 ≥">
                    <Input
                      className="h-8 tabular-nums"
                      type="number"
                      min="0"
                      step="0.001"
                      value={String(syncGroupForm.account_rate_pause_threshold)}
                      onChange={(e) =>
                        onChange((prev) => ({
                          ...prev,
                          account_rate_pause_threshold: num(e.target.value),
                        }))
                      }
                    />
                  </Field>
                  <Field label="恢复调度倍率 ≤">
                    <Input
                      className="h-8 tabular-nums"
                      type="number"
                      min="0"
                      step="0.001"
                      value={String(syncGroupForm.account_rate_resume_threshold)}
                      onChange={(e) =>
                        onChange((prev) => ({
                          ...prev,
                          account_rate_resume_threshold: num(e.target.value),
                        }))
                      }
                    />
                  </Field>
                </div>
              ) : null}
            </div>

            <div className="space-y-3 rounded-lg border border-border/80 bg-muted/15 p-3">
              <CompactSwitchLine
                id="sync-account-health-protection"
                label="账号健康保护"
                checked={syncGroupForm.health_check_enabled}
                onCheckedChange={(checked) =>
                  onChange((prev) => ({
                    ...prev,
                    health_check_enabled: checked,
                  }))
                }
              />
              <p className="text-xs leading-5 text-muted-foreground">
                默认优先复用“上游状态”页面中已关联到源倍率分组的 Sub2API 状态，不额外消耗模型调用；状态缺失、过期或不确定时自动回退真实模型探测。达到失败次数后停止目标 SUB2API 账号调度，连续正常后自动恢复。
              </p>
              {syncGroupForm.health_check_enabled ? (
                <div className="space-y-3">
                  <CompactSwitchLine
                    id="sync-health-use-upstream-status"
                    label="优先使用上游已有状态"
                    checked={syncGroupForm.health_use_upstream_status}
                    onCheckedChange={(checked) =>
                      onChange((prev) => ({
                        ...prev,
                        health_use_upstream_status: checked,
                      }))
                    }
                  />
                  <div className="grid gap-3 sm:grid-cols-2 xl:grid-cols-1">
                  <Field label="首字阈值（毫秒）">
                    <Input
                      className="h-8 tabular-nums"
                      type="number"
                      min="1"
                      step="100"
                      value={String(syncGroupForm.health_first_token_threshold_ms)}
                      onChange={(e) =>
                        onChange((prev) => ({
                          ...prev,
                          health_first_token_threshold_ms: num(e.target.value),
                        }))
                      }
                    />
                  </Field>
                  <Field label="连续失败暂停次数">
                    <Input
                      className="h-8 tabular-nums"
                      type="number"
                      min="1"
                      step="1"
                      value={String(syncGroupForm.health_failure_threshold)}
                      onChange={(e) =>
                        onChange((prev) => ({
                          ...prev,
                          health_failure_threshold: num(e.target.value),
                        }))
                      }
                    />
                  </Field>
                  <Field label="连续成功恢复次数">
                    <Input
                      className="h-8 tabular-nums"
                      type="number"
                      min="1"
                      step="1"
                      value={String(syncGroupForm.health_recovery_threshold)}
                      onChange={(e) =>
                        onChange((prev) => ({
                          ...prev,
                          health_recovery_threshold: num(e.target.value),
                        }))
                      }
                    />
                  </Field>
                  {syncGroupForm.health_use_upstream_status ? (
                    <Field label="状态最大有效期（秒）">
                      <Input
                        className="h-8 tabular-nums"
                        type="number"
                        min="1"
                        step="30"
                        value={String(syncGroupForm.health_upstream_status_max_age_seconds)}
                        onChange={(e) =>
                          onChange((prev) => ({
                            ...prev,
                            health_upstream_status_max_age_seconds: num(e.target.value),
                          }))
                        }
                      />
                    </Field>
                  ) : null}
                  </div>
                </div>
              ) : null}
            </div>

            <div className="space-y-3 rounded-lg border border-border/80 bg-muted/15 p-3">
              <div className="flex items-center gap-2">
                <div className="min-w-0 flex-1">
                  <CompactSwitchLine
                    id="target-group-rate-adjustment"
                    label="目标分组自动调价"
                    checked={syncGroupForm.target_group_rate_adjustment_enabled}
                    onCheckedChange={(checked) =>
                      onChange((prev) => ({
                        ...prev,
                        target_group_rate_adjustment_enabled: checked,
                      }))
                    }
                  />
                </div>
                {syncGroupForm.target_group_rate_adjustment_active ? (
                  <Badge
                    variant="secondary"
                    className="border-amber-500/30 bg-amber-500/10 text-amber-700 dark:text-amber-300"
                  >
                    调价生效中
                  </Badge>
                ) : null}
              </div>
              <p className="text-xs leading-5 text-muted-foreground">
                平均倍率规则与高倍率占比规则按“任一满足”触发，并统一调整当前选择的目标分组。
              </p>
              {syncGroupForm.target_group_rate_adjustment_enabled ||
              syncGroupForm.target_group_rate_adjustment_active ? (
                <div className="grid gap-3 sm:grid-cols-2 xl:grid-cols-3">
                  <Field label="平均倍率 ≥">
                    <Input
                      className="h-8 tabular-nums"
                      type="number"
                      min="0"
                      step="0.001"
                      value={String(syncGroupForm.target_group_rate_average_threshold)}
                      onChange={(e) =>
                        onChange((prev) => ({
                          ...prev,
                          target_group_rate_average_threshold: num(e.target.value),
                        }))
                      }
                    />
                  </Field>
                  <Field label="高倍率判定 ≥">
                    <Input
                      className="h-8 tabular-nums"
                      type="number"
                      min="0"
                      step="0.001"
                      value={String(syncGroupForm.target_group_rate_high_threshold)}
                      onChange={(e) =>
                        onChange((prev) => ({
                          ...prev,
                          target_group_rate_high_threshold: num(e.target.value),
                        }))
                      }
                    />
                  </Field>
                  <Field label="高倍率账号占比 ≥ %">
                    <Input
                      className="h-8 tabular-nums"
                      type="number"
                      min="0"
                      max="100"
                      step="1"
                      value={String(syncGroupForm.target_group_rate_high_percentage)}
                      onChange={(e) =>
                        onChange((prev) => ({
                          ...prev,
                          target_group_rate_high_percentage: num(e.target.value),
                        }))
                      }
                    />
                  </Field>
                  <Field label="触发后分组倍率">
                    <Input
                      className="h-8 tabular-nums"
                      type="number"
                      min="0"
                      step="0.001"
                      value={String(syncGroupForm.target_group_rate_adjusted_value)}
                      onChange={(e) =>
                        onChange((prev) => ({
                          ...prev,
                          target_group_rate_adjusted_value: num(e.target.value),
                        }))
                      }
                    />
                  </Field>
                  <Field label="调价冷却（分钟）">
                    <Input
                      className="h-8 tabular-nums"
                      type="number"
                      min="0"
                      step="1"
                      value={String(syncGroupForm.target_group_rate_cooldown_minutes)}
                      onChange={(e) =>
                        onChange((prev) => ({
                          ...prev,
                          target_group_rate_cooldown_minutes: num(e.target.value),
                        }))
                      }
                    />
                  </Field>
                  <div className="flex items-end">
                    <CompactSwitchLine
                      id="target-group-rate-restore"
                      label="解除后恢复原倍率"
                      checked={syncGroupForm.target_group_rate_restore_enabled}
                      onCheckedChange={(checked) =>
                        onChange((prev) => ({
                          ...prev,
                          target_group_rate_restore_enabled: checked,
                        }))
                      }
                    />
                  </div>
                </div>
              ) : null}
            </div>
          </div>

          {syncGroupForm.pool_mode_enabled ||
          syncGroupForm.custom_error_codes_enabled ? (
            <div className="grid gap-3 md:grid-cols-3">
              {syncGroupForm.pool_mode_enabled ? (
                <>
                  <Field label="池模式重试次数">
                    <Input
                      className="h-8"
                      type="number"
                      value={String(syncGroupForm.pool_mode_retry_count)}
                      onChange={(e) =>
                        onChange((prev) => ({
                          ...prev,
                          pool_mode_retry_count: num(e.target.value),
                        }))
                      }
                    />
                  </Field>
                  <Field label="池模式重试状态码">
                    <Input
                      className="h-8"
                      value={syncGroupForm.pool_mode_retry_status_codes}
                      placeholder="429,500,502"
                      onChange={(e) =>
                        onChange((prev) => ({
                          ...prev,
                          pool_mode_retry_status_codes: e.target.value,
                        }))
                      }
                    />
                  </Field>
                </>
              ) : null}
              {syncGroupForm.custom_error_codes_enabled ? (
                <Field label="自定义错误码">
                  <Input
                    className="h-8"
                    value={syncGroupForm.custom_error_codes}
                    placeholder="40001,40002"
                    onChange={(e) =>
                      onChange((prev) => ({
                        ...prev,
                        custom_error_codes: e.target.value,
                      }))
                    }
                  />
                </Field>
              ) : null}
            </div>
          ) : null}
        </div>
      </section>

      <section className="rounded-xl border border-border bg-background/80 p-3 sm:p-4">
        <div className="mb-4 flex flex-col gap-3 md:flex-row md:items-center md:justify-between">
          <div className="space-y-1">
            <p className="text-sm font-semibold text-foreground">同步账号</p>
            <p className="text-xs text-muted-foreground">
              每行会独立创建源 API Key 和目标账号。
            </p>
          </div>
          <div className="flex flex-wrap gap-2">
            <Tooltip delayDuration={150}>
              <TooltipTrigger asChild>
                <span>
                  <Button
                    type="button"
                    size="sm"
                    variant="outline"
                    onClick={() => void refreshAllSourceModels(false)}
                    disabled={batchModelsBusy || syncGroupForm.model_limits_mode !== "sync_upstream"}
                  >
                    <RefreshCw className={cn("size-3.5", batchModelsBusy && "animate-spin")} />
                    刷新全部模型
                  </Button>
                </span>
              </TooltipTrigger>
              <TooltipContent className="max-w-64 text-xs">
                按每个账号自己的源渠道和源分组读取模型；相同来源只请求一次。
              </TooltipContent>
            </Tooltip>
            <Button
              type="button"
              size="sm"
              variant="outline"
              onClick={followAllUpstreamModels}
              disabled={batchModelsBusy || syncGroupForm.model_limits_mode !== "sync_upstream"}
            >
              全部跟随上游
            </Button>
            <Tooltip delayDuration={150}>
              <TooltipTrigger asChild>
                <span>
                  <Button
                    type="button"
                    size="sm"
                    variant="outline"
                    onClick={() => void refreshAllSourceModels(true)}
                    disabled={batchModelsBusy || syncGroupForm.model_limits_mode !== "sync_upstream"}
                  >
                    <Check className="size-3.5" />
                    刷新并锁定白名单
                  </Button>
                </span>
              </TooltipTrigger>
              <TooltipContent className="max-w-72 text-xs">
                读取每个账号当前上游模型，并分别写入该账号白名单；不会拿一个账号的模型覆盖另一个账号。
              </TooltipContent>
            </Tooltip>
            <Button
              type="button"
              size="sm"
              variant="outline"
              className="w-full sm:w-auto"
              onClick={addAccount}
            >
              <Plus className="size-3.5" />
              添加账号
            </Button>
          </div>
        </div>

        <div className="overflow-x-auto">
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead className="min-w-44">源渠道</TableHead>
                <TableHead className="min-w-44">源分组</TableHead>
                <TableHead className="min-w-28">倍率换算</TableHead>
                <TableHead className="min-w-32">账号计费倍率</TableHead>
                <TableHead className="min-w-28">排序权重</TableHead>
                <TableHead className="min-w-24">并发</TableHead>
                <TableHead className="min-w-32">代理</TableHead>
                <TableHead className="min-w-28">账号状态</TableHead>
                <TableHead className="min-w-36">
                  <span className="flex items-center gap-1">
                    调度策略
                    <Tooltip delayDuration={150}>
                      <TooltipTrigger asChild>
                        <button
                          type="button"
                          className="text-muted-foreground transition-colors hover:text-foreground"
                        >
                          <HelpCircle className="size-3.5" />
                          <span className="sr-only">调度策略说明</span>
                        </button>
                      </TooltipTrigger>
                      <TooltipContent side="top" className="max-w-72 text-xs">
                        自动调度会按同步与模型测试结果启停；强制暂停保持账号启用，但不参与目标端调度。
                      </TooltipContent>
                    </Tooltip>
                  </span>
                </TableHead>
                <TableHead className="min-w-56">
                  <span className="flex items-center gap-1">
                    模型白名单
                    <Tooltip delayDuration={150}>
                      <TooltipTrigger asChild>
                        <button
                          type="button"
                          className="relative text-muted-foreground transition-colors after:absolute after:-inset-3 hover:text-foreground"
                        >
                          <HelpCircle className="size-3.5" />
                          <span className="sr-only">模型白名单说明</span>
                        </button>
                      </TooltipTrigger>
                      <TooltipContent side="top" className="max-w-72 text-xs">
                        不选择时同步该账号的全部上游模型；选择后只同步上游当前支持的白名单模型。
                      </TooltipContent>
                    </Tooltip>
                  </span>
                </TableHead>
                <TableHead className="min-w-56">
                  <span className="flex items-center gap-1">
                    测试模型
                    <Tooltip delayDuration={150}>
                      <TooltipTrigger asChild>
                        <button
                          type="button"
                          className="text-muted-foreground transition-colors hover:text-foreground"
                        >
                          <HelpCircle className="size-3.5" />
                          <span className="sr-only">测试功能说明</span>
                        </button>
                      </TooltipTrigger>
                      <TooltipContent side="top" className="max-w-64 text-xs">
                        选择模型后，应用同步会调用 Sub2API 测试目标账号；测试通过启用调度，失败禁用调度。
                      </TooltipContent>
                    </Tooltip>
                  </span>
                </TableHead>
                <TableHead className="min-w-52">
                  <span className="flex items-center gap-1">
                    健康探测
                    <Tooltip delayDuration={150}>
                      <TooltipTrigger asChild>
                        <button
                          type="button"
                          className="text-muted-foreground transition-colors hover:text-foreground"
                        >
                          <HelpCircle className="size-3.5" />
                          <span className="sr-only">健康探测说明</span>
                        </button>
                      </TooltipTrigger>
                      <TooltipContent side="top" className="max-w-72 text-xs">
                        默认继承分组健康保护；可将单个账号排除。模型留空时由目标 Sub2API 自动选择该账号的第一个模型。
                      </TooltipContent>
                    </Tooltip>
                  </span>
                </TableHead>
                <TableHead className="w-12" />
              </TableRow>
            </TableHeader>
            <TableBody>
              {sortedAccountRows.map(({ account, index, rate }) => {
                const sourceGroups = sourceGroupsFor(account);
                const calculatedRate = rate;
                const selectedTestModel = account.test_model.trim();
                const sourceTestModels = sourceModelsByRow[index] ?? [];
                const selectedWhitelist = uniqueModels(account.model_whitelist);
                const whitelistOptions = uniqueModels([
                  ...sourceTestModels,
                  ...selectedWhitelist,
                ]);
                const rowTestModels = uniqueModels(
                  selectedWhitelist.length > 0
                    ? [...selectedWhitelist, selectedTestModel]
                    : [
                        ...testModelOptions,
                        ...sourceTestModels,
                        selectedTestModel,
                      ],
                );
                const isLoadingModels = sourceModelsLoadingByRow[index];
                return (
                  <TableRow key={account.id ?? index}>
                    <TableCell>
                      <Select
                        value={
                          account.source_channel_id
                            ? String(account.source_channel_id)
                            : "0"
                        }
                        onValueChange={(value) => {
                          const channelID = Number(value);
                          const nextAccount = {
                            ...account,
                            source_channel_id: channelID,
                            source_group_id: "",
                            source_group_name: "",
                            test_model: "",
                            health_test_model: "",
                            model_whitelist: [],
                          };
                          updateAccount(index, nextAccount);
                          void onLoadSourceGroups(channelID);
                          void loadSourceModels(
                            index,
                            syncGroupForm.platform,
                            nextAccount,
                          );
                        }}
                      >
                        <SelectTrigger className="w-44">
                          <SelectValue placeholder="选择源渠道" />
                        </SelectTrigger>
                        <SelectContent>
                          <SelectItem value="0">请选择</SelectItem>
                          {channels.map((channel) => (
                            <SelectItem
                              key={channel.id}
                              value={String(channel.id)}
                            >
                              {channel.name}
                            </SelectItem>
                          ))}
                        </SelectContent>
                      </Select>
                    </TableCell>
                    <TableCell>
                      <Select
                        value={sourceGroupSelectValue(account)}
                        onValueChange={(value) => {
                          const sourceGroup = sourceGroups.find(
                            (group) => sourceGroupOptionValue(group) === value,
                          );
                          const patch = {
                            source_group_id:
                              sourceGroup?.remote_group_id == null
                                ? ""
                                : String(sourceGroup.remote_group_id),
                            // 有 ID 时也保留名称（sub2api）；仅 none 时清空
                            source_group_name:
                              value === "none"
                                ? ""
                                : (sourceGroup?.model_name ?? "").trim(),
                            test_model: "",
                            health_test_model: "",
                            model_whitelist: [],
                          };
                          const nextAccount = { ...account, ...patch };
                          updateAccount(index, patch);
                          void loadSourceModels(
                            index,
                            syncGroupForm.platform,
                            nextAccount,
                          );
                        }}
                        disabled={!account.source_channel_id}
                      >
                        <SelectTrigger className="w-44">
                          {(() => {
                            const selected = sourceGroups.find(
                              (g) => sourceGroupOptionValue(g) === sourceGroupSelectValue(account),
                            );
                            if (selected) {
                              return <SelectValue>{selected.model_name} · {formatRatio(selected.ratio)}</SelectValue>;
                            }
                            return <SelectValue placeholder="不绑定分组" />;
                          })()}
                        </SelectTrigger>
                        <SelectContent>
                          <SelectItem value="none">不绑定分组</SelectItem>
                          {sourceGroups.length === 0 ? (
                            <SelectItem value="no-compatible-group" disabled>
                              当前平台无可选源分组
                            </SelectItem>
                          ) : null}
                          {sourceGroups.map((group) => (
                            <SelectItem
                              key={group.id}
                              value={sourceGroupOptionValue(group)}
                            >
                              <span className="flex flex-col items-start">
                                <span>{group.model_name} · {formatRatio(group.ratio)}</span>
                                <span className="max-w-96 whitespace-normal break-words text-[11px] text-muted-foreground">
                                  {group.description || "无描述"}
                                </span>
                              </span>
                            </SelectItem>
                          ))}
                        </SelectContent>
                      </Select>
                    </TableCell>
                    <TableCell>
                      <Select
                        value={account.rate_convert_mode}
                        onValueChange={(value) =>
                          updateAccount(index, {
                            rate_convert_mode:
                              value as UpstreamSyncRateConvertMode,
                          })
                        }
                      >
                        <SelectTrigger className="w-28">
                          <SelectValue />
                        </SelectTrigger>
                        <SelectContent>
                          <SelectItem value="raw">原值</SelectItem>
                          <SelectItem value="multiply_100">x100</SelectItem>
                          <SelectItem value="divide_100">/100</SelectItem>
                          <SelectItem value="custom">自定义</SelectItem>
                        </SelectContent>
                      </Select>
                    </TableCell>
                    <TableCell>
                      <Input
                        className="w-32"
                        type="number"
                        step="0.01"
                        value={
                          account.rate_convert_mode === "custom"
                            ? String(account.rate_convert_value)
                            : formatRate(calculatedRate)
                        }
                        disabled={account.rate_convert_mode !== "custom"}
                        onChange={(e) =>
                          updateAccount(index, {
                            rate_convert_value: Number(e.target.value || 0),
                          })
                        }
                      />
                    </TableCell>
                    <TableCell>
                      <Input
                        className="w-28"
                        type="number"
                        step="0.01"
                        value={String(account.weight)}
                        onChange={(e) =>
                          updateAccount(index, { weight: num(e.target.value) })
                        }
                      />
                    </TableCell>
                    <TableCell>
                      <Input
                        className="w-24"
                        type="number"
                        value={String(account.concurrency)}
                        onChange={(e) =>
                          updateAccount(index, {
                            concurrency: num(e.target.value),
                          })
                        }
                      />
                    </TableCell>
                    <TableCell>
                      <Select
                        value={account.proxy_id || "none"}
                        onValueChange={(value) =>
                          updateAccount(index, {
                            proxy_id: value === "none" ? "" : value,
                          })
                        }
                      >
                        <SelectTrigger className="w-32">
                          <SelectValue />
                        </SelectTrigger>
                        <SelectContent>
                          <SelectItem value="none">不使用代理</SelectItem>
                          {targetProxies.map((proxy) => (
                            <SelectItem key={proxy.id} value={String(proxy.id)}>
                              {proxy.name} · {proxy.protocol} · {proxy.host}:
                              {proxy.port}
                            </SelectItem>
                          ))}
                          {account.proxy_id &&
                          !targetProxies.some(
                            (proxy) => String(proxy.id) === account.proxy_id,
                          ) ? (
                            <SelectItem value={account.proxy_id}>
                              代理 ID {account.proxy_id}
                            </SelectItem>
                          ) : null}
                        </SelectContent>
                      </Select>
                    </TableCell>
                    <TableCell>
                      <Select
                        value={account.enabled ? "enabled" : "disabled"}
                        onValueChange={(value) =>
                          updateAccount(index, { enabled: value === "enabled" })
                        }
                      >
                        <SelectTrigger className="w-24">
                          <SelectValue />
                        </SelectTrigger>
                        <SelectContent>
                          <SelectItem value="enabled">启用</SelectItem>
                          <SelectItem value="disabled">禁用</SelectItem>
                        </SelectContent>
                      </Select>
                    </TableCell>
                    <TableCell>
                      <Select
                        value={account.scheduling_policy}
                        onValueChange={(value) =>
                          updateAccount(index, {
                            scheduling_policy:
                              value as UpstreamSyncSchedulingPolicy,
                          })
                        }
                      >
                        <SelectTrigger className="w-32">
                          <SelectValue />
                        </SelectTrigger>
                        <SelectContent>
                          <SelectItem value="auto">自动调度</SelectItem>
                          <SelectItem value="paused">强制暂停</SelectItem>
                        </SelectContent>
                      </Select>
                    </TableCell>
                    <TableCell>
                      <ModelWhitelistPicker
                        value={selectedWhitelist}
                        models={whitelistOptions}
                        loading={isLoadingModels}
                        disabled={syncGroupForm.model_limits_mode !== "sync_upstream"}
                        onChange={(models) =>
                          updateAccount(index, {
                            model_whitelist: models,
                            test_model:
                              models.length > 0 &&
                              selectedTestModel &&
                              !models.includes(selectedTestModel)
                                ? ""
                                : account.test_model,
                          })
                        }
                      />
                    </TableCell>
                    <TableCell>
                      <TestModelPicker
                        enabled={account.test_enabled}
                        value={selectedTestModel}
                        models={rowTestModels}
                        loading={isLoadingModels}
                        onChange={(enabled, model) =>
                          updateAccount(index, {
                            test_enabled: enabled,
                            test_model: model,
                          })
                        }
                      />
                    </TableCell>
                    <TableCell>
                      <div className="space-y-2">
                        <Select
                          value={account.health_check_mode}
                          onValueChange={(value) =>
                            updateAccount(index, {
                              health_check_mode:
                                value as UpstreamSyncHealthCheckMode,
                            })
                          }
                        >
                          <SelectTrigger className="h-8 w-36">
                            <SelectValue />
                          </SelectTrigger>
                          <SelectContent>
                            <SelectItem value="inherit">继承分组</SelectItem>
                            <SelectItem value="disabled">不参与探测</SelectItem>
                          </SelectContent>
                        </Select>
                        <Input
                          className="h-8 w-48"
                          value={account.health_test_model}
                          placeholder="探测模型（留空自动）"
                          disabled={account.health_check_mode === "disabled"}
                          onChange={(e) =>
                            updateAccount(index, {
                              health_test_model: e.target.value,
                            })
                          }
                        />
                      </div>
                    </TableCell>
                    <TableCell>
                      <Button
                        size="icon-sm"
                        variant="ghost"
                        className="text-destructive hover:bg-destructive/10 hover:text-destructive"
                        onClick={() => removeAccount(index)}
                        disabled={syncGroupForm.accounts.length <= 1}
                      >
                        <Trash2 className="size-4" />
                      </Button>
                    </TableCell>
                  </TableRow>
                );
              })}
            </TableBody>
          </Table>
        </div>
      </section>

      <DialogFooter className="sticky bottom-0 -mx-3 border-t bg-background/95 px-3 pt-3 backdrop-blur sm:static sm:mx-0 sm:border-0 sm:bg-transparent sm:px-0 sm:pt-0">
        <Button variant="outline" className="w-full sm:w-auto" onClick={onCancel}>
          取消
        </Button>
        <Button
          className="w-full sm:w-auto"
          onClick={onSave}
          disabled={busy === "sync-group"}
        >
          {syncGroupForm.id ? "保存分组" : "新增分组"}
        </Button>
      </DialogFooter>
    </div>
  );
}

function Panel({
  title,
  description,
  action,
  children,
}: {
  title: string;
  description: string;
  action?: React.ReactNode;
  children: React.ReactNode;
}) {
  return (
    <section className="ops-panel border border-border/80 bg-muted/20 p-5">
      <div className="mb-5 flex flex-col gap-3 sm:flex-row sm:items-start sm:justify-between">
        <div className="space-y-1">
          <p className="ops-panel-title text-base font-semibold text-foreground">{title}</p>
          <p className="max-w-2xl text-sm leading-6 text-muted-foreground">
            {description}
          </p>
        </div>
        {action}
      </div>
      {children}
    </section>
  );
}

function Field({
  label,
  children,
}: {
  label: string;
  children: React.ReactNode;
}) {
  return (
    <div className="space-y-2">
      <Label className="text-xs font-medium text-foreground">{label}</Label>
      {children}
    </div>
  );
}

function SwitchLine({
  id,
  label,
  description,
  checked,
  onCheckedChange,
}: {
  id: string;
  label: string;
  description: string;
  checked: boolean;
  onCheckedChange: (checked: boolean) => void;
}) {
  return (
    <div className="ops-switch-row flex items-start justify-between gap-4 border border-border bg-background/90 px-4 py-3">
      <div className="space-y-1">
        <Label htmlFor={id} className="text-sm font-medium text-foreground">
          {label}
        </Label>
        <p className="text-[11px] leading-5 text-muted-foreground">
          {description}
        </p>
      </div>
      <Switch id={id} checked={checked} onCheckedChange={onCheckedChange} />
    </div>
  );
}

function CompactSwitchLine({
  id,
  label,
  checked,
  onCheckedChange,
}: {
  id: string;
  label: string;
  checked: boolean;
  onCheckedChange: (checked: boolean) => void;
}) {
  return (
    <div className="ops-compact-switch-row flex h-9 items-center justify-between gap-3 border border-border bg-background/90 px-3">
      <Label htmlFor={id} className="text-xs font-medium text-foreground">
        {label}
      </Label>
      <Switch id={id} checked={checked} onCheckedChange={onCheckedChange} />
    </div>
  );
}

function syncLogActionLabel(action: string) {
  const labels: Record<string, string> = {
    apply: "应用同步",
    delete_managed: "删除托管对象",
    health_check: "健康探测",
  };
  return labels[action] ?? action;
}

type ApplyMessageRow = {
  label: string;
  text: string;
  tone: "success" | "danger";
};

function ApplyMessageBox({ message }: { message: string }) {
  const rows = buildApplyMessageRows(message);

  return (
    <div className="mt-3 max-h-80 overflow-auto rounded-none border border-border bg-muted/30 px-3 py-2.5 animate-in fade-in slide-in-from-top-1 transition-[opacity,transform] duration-500 ease-out opacity-100">
      <ul className="space-y-1.5">
        {rows.map((row, index) => {
          const Icon = row.tone === "danger" ? XCircle : CheckCircle2;
          return (
            <li
              key={`${row.label}-${index}`}
              className="flex items-start gap-2 text-xs animate-in fade-in duration-200"
            >
              <Icon
                className={cn(
                  "mt-0.5 size-3.5 shrink-0",
                  row.tone === "danger" ? "text-danger" : "text-success",
                )}
                aria-hidden="true"
              />
              <span className="w-16 shrink-0 truncate text-[11px] text-muted-foreground">
                {row.label}
              </span>
              <div className="min-w-0 flex-1">
                <span
                  className={cn(
                    "block whitespace-pre-wrap break-words text-foreground",
                    row.tone === "danger" && "text-danger",
                  )}
                >
                  {row.text}
                </span>
              </div>
            </li>
          );
        })}
      </ul>
    </div>
  );
}

function buildApplyMessageRows(message: string): ApplyMessageRow[] {
  const rows: ApplyMessageRow[] = [];
  let section: ApplyMessageRow["tone"] = "success";

  for (const rawLine of message.split(/\r?\n/)) {
    const line = rawLine.trim();
    if (!line) continue;

    if (line === "成功账号：" || line === "成功账号:") {
      section = "success";
      continue;
    }
    if (line === "失败账号：" || line === "失败账号:") {
      section = "danger";
      continue;
    }
    if (line === "变动账号：" || line === "变动账号:") {
      section = "success";
      continue;
    }

    if (line.startsWith("- ")) {
      const content = line.slice(2).trim();
      const parsed = parseApplyMessageLine(content);
      rows.push({
        label: parsed.label || (section === "danger" ? "失败" : "明细"),
        text: parsed.text || content,
        tone: section,
      });
      continue;
    }

    const parsed = parseApplyMessageLine(line);
    rows.push({
      label: parsed.label || "结果",
      text: parsed.text || line,
      tone: line.includes("failed") ? "danger" : "success",
    });
  }

  return rows.length > 0
    ? rows
    : [{ label: "错误", text: message, tone: "danger" }];
}

function parseApplyMessageLine(line: string) {
  const match = line.match(/^([^：:]+)[：:]\s*(.*)$/);
  if (!match) return { label: "", text: line };

  const labels: Record<string, string> = {
    同步分组: "分组",
    目标上游: "上游",
    目标分组: "目标",
    排序方向: "排序",
  };
  const label = match[1].trim();
  return {
    label: labels[label] ?? label,
    text: match[2].trim(),
  };
}

function StatusBadge({ status }: { status: string }) {
  const labelMap: Record<string, string> = {
    enabled: "启用",
    disabled: "禁用",
    ok: "正常",
    failed: "失败",
    active: "启用",
    inactive: "停用",
    missing: "缺失",
    applied: "已应用",
    blocked_missing_group: "分组缺失",
    cron_enabled: "自动同步",
    cron_disabled: "已暂停",
  };
  const isDanger =
    status === "failed" ||
    status === "missing" ||
    status === "blocked_missing_group" ||
    status === "inactive";
  if (isDanger) {
    return (
      <Badge
        variant="outline"
        className="border-transparent bg-danger/10 text-danger"
      >
        {labelMap[status] ?? status}
      </Badge>
    );
  }
  const tone =
    status === "disabled" || status === "cron_disabled"
      ? "bg-slate-100 text-slate-500"
      : "bg-emerald-50 text-emerald-700";
  return (
    <Badge variant="outline" className={cn("border-transparent", tone)}>
      {labelMap[status] ?? status}
    </Badge>
  );
}

function EmptyBox({ text }: { text: string }) {
  return (
    <div className="ops-empty-state border border-dashed border-border bg-background/70 px-4 py-6 text-sm text-muted-foreground">
      {text}
    </div>
  );
}
