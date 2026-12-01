import { useState } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { Alert, Button, Card, Flex, Form, InputNumber, Modal, Select, Skeleton, Switch, Tag, Typography } from 'antd'
import { DeleteOutlined, PlusOutlined, ReloadOutlined } from '@ant-design/icons'
import { get, keys, post, put, useAction } from '../api/hooks'
import type { Job, LightsailFirewallRule, LightsailNetwork as Network, LightsailNetworkProfile, Server } from '../api/types'
import { fmtDate } from '../lib/format'
import { jobStatus } from '../lib/labels'
import { useOpenJob } from './JobViewer'
import { StatusTag } from './StatusTag'

const presets = [80, 443, 2053, 2083, 2087, 2096, 8080, 8443]
const protocols = [{ value: 'tcp', label: 'TCP' }, { value: 'udp', label: 'UDP' }]
const ruleStatus = {
  added: { label: 'اضافه شد', color: 'success' },
  open: { label: 'از قبل باز', color: 'success' },
  restricted: { label: 'محدودیت موجود حفظ شد', color: 'warning' },
  protected: { label: 'پورت مدیریت', color: 'warning' },
  failed: { label: 'ناموفق', color: 'error' },
}

interface ProfileModalProps {
  accountId: number
  accountEnabled: boolean
  open: boolean
  onClose: () => void
}

export function LightsailNetworkProfileModal({ accountId, accountEnabled, open, onClose }: ProfileModalProps) {
  const qc = useQueryClient()
  const key = keys.lightsailNetworkProfile(accountId)
  const path = `/providers/${accountId}/lightsail-network-profile`
  const profile = useQuery({ queryKey: key, queryFn: () => get<LightsailNetworkProfile>(path), enabled: open, retry: false })
  const save = useAction((values: LightsailNetworkProfile) => put<{ profile: LightsailNetworkProfile; jobs: Job[] }>(path, values), {
    success: 'پروفایل شبکه ذخیره شد',
    invalidate: [['lightsail-network'], ['jobs']],
    onSuccess: ({ profile: saved }) => {
      qc.setQueryData(key, saved)
      onClose()
    },
  })

  return (
    <Modal open={open} onCancel={onClose} footer={null} closable={!save.isPending} mask={{ closable: !save.isPending }}
      keyboard={!save.isPending} destroyOnHidden title="پروفایل شبکه Lightsail">
      {profile.isPending && <Skeleton active />}
      {profile.error && <Alert showIcon type="error" title="خواندن پروفایل ناموفق بود" description={profile.error.message}
        action={<Button onClick={() => profile.refetch()}>تلاش دوباره</Button>} />}
      {profile.data && <NetworkProfileForm key={accountId} profile={profile.data} accountEnabled={accountEnabled}
        saving={save.isPending} error={save.error?.message} onSave={save.mutate} onCancel={onClose} />}
    </Modal>
  )
}

function NetworkProfileForm({ profile, accountEnabled, saving, error, onSave, onCancel }: {
  profile: LightsailNetworkProfile
  accountEnabled: boolean
  saving: boolean
  error?: string
  onSave: (values: LightsailNetworkProfile) => void
  onCancel: () => void
}) {
  const [form] = Form.useForm<LightsailNetworkProfile>()
  const ports = Form.useWatch('ports', form) ?? profile.ports
  const enabled = Form.useWatch('enabled', form) ?? profile.enabled
  return (
    <Form form={form} layout="vertical" initialValues={profile} onFinish={onSave} requiredMark={false}>
      <Typography.Paragraph type="secondary">
        با ذخیرهٔ پروفایل فعال، پورت‌ها همراه با اینباندهای تمپلیت AWS روی همهٔ Lightsailهای متصل این حساب اعمال می‌شوند.
        Ruleهای جدید برای IPv4 عمومی هستند و دسترسی محدود موجود حفظ می‌شود. پورت مدیریت 3x-ui و 22/TCP مستثنا هستند.
        حذف پورت از پروفایل فقط آن را از اعمال‌های بعدی خارج می‌کند.
      </Typography.Paragraph>
      {!accountEnabled && <Alert showIcon type="info" title="برای فعال‌کردن پروفایل، ابتدا حساب ارائه‌دهنده را فعال کنید." />}
      <Form.Item name="enabled" label="اعمال خودکار Ruleهای شبکه" valuePropName="checked">
        <Switch disabled={saving || (!accountEnabled && !profile.enabled)} aria-label="اعمال خودکار Ruleهای شبکه" />
      </Form.Item>
      <Typography.Text strong>پورت‌های رایج TCP</Typography.Text>
      <Flex gap={8} wrap style={{ marginBlock: '8px 16px' }} dir="ltr" justify="end">
        {presets.map((port) => <Button key={port} disabled={saving || ports.some((p) => p?.port === port && p.protocol === 'tcp')}
          onClick={() => form.setFieldValue('ports', [...(form.getFieldValue('ports') ?? []), { port, protocol: 'tcp' }])}>
          {port}
        </Button>)}
      </Flex>
      <Form.List name="ports">
        {(fields, { add, remove }) => (
          <>
            {fields.map(({ key, name }) => (
              <Flex key={key} gap={8} align="start">
                <Form.Item name={[name, 'port']} label="پورت" style={{ flex: 1 }}
                  rules={[{ required: true, type: 'integer', min: 1, max: 65535, message: 'عدد صحیح بین ۱ تا ۶۵۵۳۵ وارد کنید.' }]}>
                  <InputNumber dir="ltr" min={1} max={65535} disabled={saving} style={{ width: '100%' }} />
                </Form.Item>
                <Form.Item name={[name, 'protocol']} label="پروتکل" style={{ flex: 1 }} rules={[{ required: true }]}>
                  <Select options={protocols} disabled={saving} />
                </Form.Item>
                <Button aria-label={`حذف پورت ردیف ${name + 1}`} icon={<DeleteOutlined />} disabled={saving}
                  style={{ marginTop: 30 }} onClick={() => remove(name)} />
              </Flex>
            ))}
            <Button icon={<PlusOutlined />} disabled={saving} onClick={() => add({ protocol: 'tcp' })}>پورت سفارشی</Button>
          </>
        )}
      </Form.List>
      {error && <Alert showIcon type="error" title="ذخیرهٔ پروفایل ناموفق بود" description={error} style={{ marginTop: 16 }} />}
      <Flex gap={8} justify="end" wrap style={{ marginTop: 20 }}>
        <Button disabled={saving} onClick={onCancel}>انصراف</Button>
        <Button type="primary" htmlType="submit" loading={saving} disabled={!accountEnabled && enabled}>ذخیرهٔ پروفایل</Button>
      </Flex>
    </Form>
  )
}

export function LightsailNetworkTab({ server, active }: { server: Server; active: boolean }) {
  const [editor, setEditor] = useState(false)
  const openJob = useOpenJob()
  const key = keys.lightsailNetwork(server.id)
  const path = `/servers/${server.id}/lightsail-network`
  const network = useQuery({ queryKey: key, queryFn: () => get<Network>(path), enabled: active, retry: false })
  const apply = useAction(() => post<Job>(`${path}/apply`), {
    success: 'اعمال Ruleهای شبکه در صف قرار گرفت',
    invalidate: [key, ['jobs']],
    onSuccess: (job) => openJob(job.id),
  })
  const data = network.data
  const report = data?.report
  const job = data?.job
  const busy = job?.status === 'queued' || job?.status === 'running'

  return (
    <Flex vertical gap={12}>
      <Card size="small" title="پروفایل شبکه Lightsail">
        <Flex justify="space-between" align="center" gap={12} wrap>
          {data && <Tag color={data.profile_enabled ? 'success' : 'default'}>{data.profile_enabled ? 'اعمال خودکار فعال' : 'اعمال خودکار غیرفعال'}</Tag>}
          <Flex gap={8} wrap>
            <Button onClick={() => setEditor(true)}>ویرایش پروفایل حساب</Button>
            <Button loading={apply.isPending} disabled={!data?.profile_enabled || busy || server.provider_account?.enabled === false}
              onClick={() => apply.mutate()}>اعمال دوباره</Button>
          </Flex>
        </Flex>
        {(job || report) && <Flex align="center" wrap gap={8} style={{ marginTop: 12 }}>
          {job && <>
            <StatusTag map={jobStatus} value={job.status} />
            <Button type="link" size="small" onClick={() => openJob(job.id)}>جزئیات آخرین کار پروفایل</Button>
          </>}
          {report && <Typography.Text type="secondary">آخرین بررسی {fmtDate(report.applied_at)}</Typography.Text>}
        </Flex>}
        {job?.status === 'failed' && job.error && job.id !== report?.job_id && <Alert showIcon type="error" title="اعمال پروفایل ناموفق بود" description={job.error} />}
        {report?.error && <Alert showIcon type="error" title="بررسی شبکه با خطا همراه بود" description={report.error} style={{ marginTop: 12 }} />}
        {report?.inbounds_pending && <Alert showIcon type="info" title="بررسی پورت‌های اینباند پس از روشن‌شدن و آماده‌شدن 3x-ui ادامه می‌یابد." style={{ marginTop: 12 }} />}
        {!!report?.ports?.length && <Flex gap={8} wrap style={{ marginTop: 12 }}>
          {report.ports.map(({ port, protocol, status }) => <Tag key={`${port}/${protocol}`} color={ruleStatus[status].color}>
            <span dir="ltr">{port}/{protocol.toUpperCase()}</span> {ruleStatus[status].label}
          </Tag>)}
        </Flex>}
      </Card>
      <Card size="small" title="Ruleهای AWS" extra={<Button icon={<ReloadOutlined />} loading={network.isFetching}
        onClick={() => network.refetch()}>خواندن دوباره</Button>}>
        {network.isPending && <Skeleton active />}
        {(data?.rules_error || network.error) && <Alert showIcon type="error" title="خواندن Ruleهای AWS ناموفق بود"
          description={data?.rules_error ?? network.error?.message} />}
        {data?.rules?.length === 0 && <Typography.Text type="secondary">AWS هیچ Rule ورودی گزارش نکرد.</Typography.Text>}
        {!!data?.rules?.length && <Flex gap={12} vertical>
          {data.rules.map((rule, index) => <FirewallRule key={index} rule={rule} />)}
        </Flex>}
      </Card>
      <LightsailNetworkProfileModal accountId={server.provider_account_id} accountEnabled={server.provider_account?.enabled !== false}
        open={editor} onClose={() => setEditor(false)} />
    </Flex>
  )
}

function FirewallRule({ rule }: { rule: LightsailFirewallRule }) {
  const label = rule.from_port === rule.to_port ? rule.from_port : `${rule.from_port}–${rule.to_port}`
  return (
    <Flex align="start" justify="space-between" gap={8} wrap>
      <Flex align="center" gap={8} wrap>
        <Typography.Text strong dir="ltr">{label} / {rule.protocol.toUpperCase()}</Typography.Text>
        {rule.state && <Tag color={rule.state === 'open' ? 'success' : 'default'}>{rule.state === 'open' ? 'باز' : rule.state}</Tag>}
      </Flex>
      <Flex gap={8} wrap dir="ltr" style={{ minWidth: 0, overflowWrap: 'anywhere' }}>
        {!!rule.ipv4?.length && <Typography.Text>IPv4 {rule.ipv4.join(', ')}</Typography.Text>}
        {!!rule.ipv6?.length && <Typography.Text>IPv6 {rule.ipv6.join(', ')}</Typography.Text>}
        {!!rule.aliases?.length && <Typography.Text>{rule.aliases.join(', ')}</Typography.Text>}
      </Flex>
    </Flex>
  )
}
