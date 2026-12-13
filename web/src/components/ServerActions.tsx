import { useState } from 'react'
import { Button, Checkbox, Dropdown, Flex, Modal, Space, Typography } from 'antd'
import { NotificationOutlined, MoreOutlined, PauseOutlined, PlayCircleOutlined, ReloadOutlined, SwapOutlined } from '@ant-design/icons'
import { cancelScheduledDelete, deleteServer, keys, put, scheduleDelete, serverAction, useAction, useSettings } from '../api/hooks'
import { minutesLabel } from '../lib/format'
import type { Job, Server } from '../api/types'
import { publicIP } from './ServerIP'
import { awsPanelAvailable, isAWSServer, usesLightsailStaticIP } from '../lib/aws'
import { awsDetachAction, canRun, menuActions, sshDetachAction } from './serverMenu'

/**
 * ServerActions is the action bar for one server. "Rotate IP" is the main
 * button: it is what the operator presses when Iran starts filtering the IP.
 */
export function ServerActions({ server, compact, onJob }: { server: Server; compact?: boolean; onJob?: (j: Job) => void }) {
  const [rotateOpen, setRotateOpen] = useState(false)
  const [keepOld, setKeepOld] = useState(false)
  const aws = isAWSServer(server)
  const lightsailStaticIP = usesLightsailStaticIP(server.provider_account)
  const awsAvailable = awsPanelAvailable(server)
  const [modal, modalContext] = Modal.useModal()
  const inv = [keys.servers, keys.server(server.id), ['jobs']]
  const { data: settings } = useSettings()
  const delay = minutesLabel(Math.max(1, Number(settings?.['server.delete_delay_min']) || 10))
  const run = useAction(({ action, body }: { action: string; body?: unknown }) => serverAction(server.id, action, body), {
    success: 'در صف قرار گرفت', invalidate: inv, onSuccess: (j) => onJob?.(j as Job),
  })
  const remove = useAction(() => deleteServer(server.id), { success: 'حذف در صف قرار گرفت', invalidate: inv, onSuccess: (j) => onJob?.(j as Job) })
  const schedule = useAction(() => scheduleDelete(server.id), {
    success: `کانفیگ‌ها در حال حذف از پنل‌ها؛ سرور ${delay} بعد حذف می‌شود`, invalidate: inv, onSuccess: (j) => onJob?.(j as Job),
  })
  const unschedule = useAction(() => cancelScheduledDelete(server.id), { success: 'حذف زمان‌بندی‌شده لغو شد', invalidate: inv })
  const setAdsOnly = useAction((enabled: boolean) => put<Job | undefined>(`/servers/${server.id}/ads-only`, { enabled }), {
    success: 'تغییر حالت انتشار در صف قرار گرفت', invalidate: [...inv, ['ads-servers']],
    onSuccess: (j) => { if (j) onJob?.(j) },
  })
  const enableAdsOnly = server.ads_only_pending ? server.ads_only_pending === 'enable' : !server.ads_only
  const adsOnlyItem = server.role !== 'master' && !server.delete_at ? [{
    key: 'ads-only', icon: <NotificationOutlined />,
    label: server.ads_only_error ? 'تلاش مجدد برای تغییر حالت ادز' :
      server.ads_only_pending ? 'در حال تغییر حالت ادز' : server.ads_only ? 'بازگشت به انتشار عادی' : 'انتشار فقط ادز',
    disabled: setAdsOnly.isPending || (!!server.ads_only_pending && !server.ads_only_error) || server.status !== 'active',
  }] : []
  if (server.ads_only_pending && server.ads_only_error && server.status === 'active' && !server.delete_at) {
    adsOnlyItem.push({
      key: 'ads-only-reverse', icon: <NotificationOutlined />,
      label: enableAdsOnly ? 'بازگشت به انتشار عادی' : 'برگشت به حالت فقط ادز',
      disabled: setAdsOnly.isPending,
    })
  }
  const busy = ['creating', 'rotating', 'installing', 'configuring', 'deleting', 'stopping', 'starting'].includes(server.status)
  const canKeep = server.provider_account?.capabilities?.can_keep_old_ip

  const more = [...adsOnlyItem, ...menuActions.filter((a) => a.show(server) && (awsAvailable || a.key === awsDetachAction)).flatMap((a) => [
    ...(a.divider ? [{ type: 'divider' as const }] : []),
    { key: a.key, icon: a.icon, label: a.label(server, delay), danger: a.danger, disabled: !canRun(a, server) },
  ])]

  const onMenu = (key: string) => {
    if (key === 'ads-only' || key === 'ads-only-reverse') {
      const enabled = key === 'ads-only-reverse' ? !enableAdsOnly : enableAdsOnly
      modal.confirm({
        title: enabled ? `انتشار ${server.name} فقط برای ادز` : `بازگشت ${server.name} به انتشار عادی`,
        content: enabled
          ? 'پس از تأیید انتشار ادز، کانفیگ‌های عادی همین سرور از پنل‌های مقصد حذف می‌شوند.'
          : 'کانفیگ‌های عادی با آدرس و تنظیمات فعلی دوباره منتشر می‌شوند.',
        okText: enabled ? 'فعال‌کردن فقط ادز' : 'بازگشت به انتشار عادی',
        cancelText: 'انصراف',
        onOk: () => setAdsOnly.mutateAsync(enabled),
      })
      return
    }
    const a = menuActions.find((x) => x.key === key)
    const go = () => {
      switch (key) {
        case 'delete':
        case sshDetachAction: return remove.mutateAsync()
        case 'schedule-delete': return schedule.mutateAsync()
        case 'cancel-delete': return unschedule.mutateAsync()
        default: return run.mutateAsync({ action: key })
      }
    }
    if (a?.confirm) {
      modal.confirm({
        title: a.confirm.title(`سرور ${server.name}`), content: a.confirm.content(delay),
        okText: a.confirm.okText, okButtonProps: { danger: a.danger }, cancelText: 'انصراف',
        onOk: go,
      })
      return
    }
    go().catch(() => {})
  }

  return (
    <>
      {modalContext}
      <Flex gap={4} wrap>
      {aws && server.provider_account?.enabled !== false && server.status === 'stopped' && (
        <Button type="primary" icon={<PlayCircleOutlined />} loading={run.isPending} onClick={() => run.mutate({ action: 'start' })}>روشن کردن</Button>
      )}
      {aws && server.provider_account?.enabled !== false && (server.status === 'aws_recovery' || (server.status === 'starting' && server.aws_setup)) && (
        <Button loading={run.isPending} onClick={() => run.mutate({ action: 'aws-resume' })}>ادامهٔ عملیات AWS</Button>
      )}
      {aws && awsAvailable && (
        <Button icon={<PauseOutlined />} onClick={() => modal.confirm({
          title: `سرور ${server.name} خاموش شود؟`,
          content: 'کانفیگ‌های منتشرشده تا روشن کردن دستی سرور غیرفعال می‌شوند.',
          okText: 'خاموش کردن', cancelText: 'انصراف',
          onOk: () => run.mutateAsync({ action: 'stop' }),
        })}>خاموش کردن</Button>
      )}
      {more.length > 0 && <Space.Compact>
        {awsAvailable && !server.ssh_attached && <Button type="primary" icon={<SwapOutlined />} aria-label="تعویض IP" disabled={busy || server.status === 'deleted'} onClick={() => setRotateOpen(true)}>
          {compact ? null : 'تعویض IP'}
        </Button>}
        {awsAvailable && !compact && (
          <Button icon={<ReloadOutlined />} disabled={server.status === 'deleted' || !!server.ssh_setup} loading={run.isPending && run.variables?.action === 'check'} onClick={() => run.mutate({ action: 'check' })}>
            چک
          </Button>
        )}
        <Dropdown menu={{ items: more, onClick: ({ key }) => onMenu(key) }} trigger={['click']} disabled={server.status === 'deleted'}>
          <Button icon={<MoreOutlined />} aria-label="عملیات بیشتر" />
        </Dropdown>
      </Space.Compact>}
      </Flex>

      <Modal
        open={rotateOpen}
        title={`تعویض IP سرور ${server.name}`}
        okText="تعویض IP"
        cancelText="انصراف"
        confirmLoading={run.isPending}
        onCancel={() => setRotateOpen(false)}
        onOk={async () => {
          await run.mutateAsync({ action: 'rotate', body: { keep_old: keepOld, reason: 'panel' } })
          setRotateOpen(false)
        }}
      >
        <Flex vertical gap={12}>
          <Typography.Text>
            {aws
              ? (lightsailStaticIP
                ? 'یک Static IPv4 جدید روی همان Instance روشن وصل می‌شود. اتصال‌هایی که از IP قبلی استفاده می‌کنند باید دوباره وصل شوند.'
                : 'همان Instance خاموش و روشن می‌شود. کانفیگ‌ها پس از تأیید IPv4 تازه دوباره در دسترس قرار می‌گیرند.')
              : <>IP فعلی <Typography.Text code>{publicIP(server) || '—'}</Typography.Text> کنار گذاشته می‌شود، IP جدید از ایران چک می‌شود و کانفیگ‌ها در vpn-pannel به IP جدید منتقل می‌شوند.</>}
          </Typography.Text>
          {canKeep && (
            <Checkbox checked={keepOld} onChange={(e) => setKeepOld(e.target.checked)}>
              IP قبلی نگه داشته شود تا بعداً اگر از فیلتر خارج شد دوباره استفاده شود (هزینه دارد)
            </Checkbox>
          )}
        </Flex>
      </Modal>
    </>
  )
}
