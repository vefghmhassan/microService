import { useMemo, useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { ExperimentOutlined, ReloadOutlined } from '@ant-design/icons'
import {
  Alert, Button, Card, Empty, Flex, Form, Input, InputNumber, Modal, Popconfirm, Select,
  Skeleton, Space, Switch, Table, Tag, Typography, type TableColumnsType,
} from 'antd'
import { del, get, post, put, useAction } from '../api/hooks'
import type {
  ActiveConnection, ConnectionOperator, ConnectionProbe, ConnectionQualityReport, ConnectionRoute, PassiveConnection,
} from '../api/types'
import { fmtDate, timeAgo } from '../lib/format'

const { Text } = Typography
const windows = [
  { value: '1h', label: '۱ ساعت' },
  { value: '6h', label: '۶ ساعت' },
  { value: '24h', label: '۲۴ ساعت' },
  { value: '7d', label: '۷ روز' },
]
const labels: Record<string, string> = {
  direct: 'مستقیم', ipv6: 'IPv6', cdn: 'CDN', clean: 'Clean IP', fragment: 'Fragment', panel_json: '3x-ui JSON',
}
const variantLabel = (variant: string) => variant.split('+').map((p) => labels[p] || p).join(' · ')
const count = (n: number) => n.toLocaleString('fa-IR')
const probeKey = ['connection-probes', 'devices'] as const
const probePath = '/connection-probes/devices'

export function ConnectionQualityTab({ id, active }: { id: number; active: boolean }) {
  const [window, setWindow] = useState('24h')
  const [inbound, setInbound] = useState<string>()
  const [managing, setManaging] = useState(false)
  const [editing, setEditing] = useState(false)
  const path = '/servers/' + id + '/connection-quality'
  const key = ['servers', id, 'connection-quality'] as const
  const query = useQuery({
    queryKey: [...key, window],
    queryFn: () => get<ConnectionQualityReport>(path + '?window=' + window),
    enabled: active,
    refetchInterval: active ? 30_000 : false,
  })
  const run = useAction(() => post(path + '/tests'), {
    success: 'درخواست تست برای پروب‌ها ثبت شد', invalidate: [key],
  })
  const enable = useAction((enabled: boolean) => put(path, { enabled }), { invalidate: [key] })
  const refresh = useAction(() => post('/servers/' + id + '/stats'), { success: 'آمار خوانده شد', invalidate: [key] })

  const data = query.data
  if (query.isLoading) return <Skeleton active />
  if (!data) {
    return (
      <Alert type="error" showIcon title="خواندن گزارش کیفیت اتصال ناموفق بود"
        action={<Button onClick={() => void query.refetch()}>تلاش دوباره</Button>} />
    )
  }
  const online = data.operators.reduce((n, op) => n + op.online_probes, 0)
  const ready = data.routes.some((r) => !r.issue)
  const source = { reading: 'آخرین خواندن آمار کاربران', waiting: 'در انتظار اولین خواندن آمار', error: 'خطا در آخرین خواندن آمار' }[data.source]
  const recentRequest = data.requested_at && Date.now() - Date.parse(data.requested_at) < 60_000
  const groups = new Map(data.routes.map((r) => [r.inbound_key, r.name + ' · ' + r.port]))
  return (
    <Flex vertical gap={16}>
      <Card size="small">
        <Flex wrap align="center" justify="space-between" gap={16}>
          <Flex wrap gap={8} align="center">
            <Select aria-label="بازهٔ گزارش" value={window} onChange={setWindow} options={windows} style={{ minWidth: 102 }} />
            <Select showSearch allowClear aria-label="فیلتر اینباند" placeholder="همهٔ اینباندها"
              optionFilterProp="label" value={groups.has(inbound ?? '') ? inbound : undefined} onChange={setInbound}
              style={{ minWidth: 152, maxWidth: '100%' }}
              options={Array.from(groups, ([value, label]) => ({ value, label }))} />
            <Button icon={<ExperimentOutlined />} type="primary" disabled={!data.serving || !ready || !online || !!recentRequest}
              loading={run.isPending} onClick={() => run.mutate()}>تست دوباره</Button>
          </Flex>
          <Flex wrap gap={8} align="center">
            <Space>
              <Switch checked={data.enabled} loading={enable.isPending} disabled={!data.serving}
                onChange={(value) => enable.mutate(value)} aria-label="تست دوره‌ای" />
              <Text>تست دوره‌ای</Text>
            </Space>
            <Button onClick={() => setManaging(true)}>پروب‌ها {online > 0 && '· ' + count(online)}</Button>
            <Button disabled={!data.serving || !data.credentials.length} onClick={() => setEditing(true)}>حساب‌های تست</Button>
          </Flex>
        </Flex>
        <Flex wrap align="center" gap={8} style={{ marginTop: 12 }}>
          <Text type={data.source === 'error' ? 'danger' : 'secondary'}>{source}{data.collected_at && ' · ' + fmtDate(data.collected_at)}</Text>
          {data.serving && <Button size="small" icon={<ReloadOutlined />} loading={refresh.isPending}
            onClick={() => refresh.mutate()}>خواندن آمار نود</Button>}
          {data.requested_at && <Text type="secondary">درخواست اخیر · {timeAgo(data.requested_at)}</Text>}
        </Flex>
      </Card>

      {query.isRefetchError && <Alert showIcon type="warning" title="به‌روزرسانی گزارش ناموفق بود" />}
      {!data.serving ? (
        <Empty description="این سرور در حال سرویس‌دهی به کاربران نیست." />
      ) : data.routes.length === 0 ? (
        <Empty description="فهرست مسیرها بعد از خواندن آمار نود نمایش داده می‌شود." />
      ) : data.operators.length === 0 ? (
        <Empty description="هنوز اتصال کاربر یا پروبی برای این گزارش ثبت نشده است." />
      ) : (
        <>
          <Text type="secondary">شمارش کاربران برای کل Inbound است. نتیجهٔ تست و زمان پاسخ برای هر مسیر جداست.</Text>
          <QualityMatrix data={data} inbound={groups.has(inbound ?? '') ? inbound : undefined} />
        </>
      )}

      {managing && <ConnectionProbes onClose={() => setManaging(false)} reportKey={key} />}
      {editing && <ConnectionCredentials onClose={() => setEditing(false)} serverPath={path} reportKey={key} entries={data.credentials} />}
    </Flex>
  )
}

function QualityMatrix({ data, inbound }: { data: ConnectionQualityReport; inbound?: string }) {
  const routes = data.routes.filter((r) => !inbound || r.inbound_key === inbound)
  const passive = useMemo(() => new Map(data.passive.map((p) => [p.inbound_key + '/' + p.asn, p])), [data.passive])
  const active = useMemo(() => new Map(data.active.map((p) => [p.route_id + '/' + p.asn, p])), [data.active])
  const operators = [...data.operators].sort((a, b) => {
    if (!a.asn || !b.asn) return Number(!a.asn) - Number(!b.asn)
    return b.online_probes - a.online_probes || (a.isp || '').localeCompare(b.isp || '', 'fa') || a.asn - b.asn
  })
  const columns: TableColumnsType<ConnectionOperator> = [{
    title: 'اپراتور',
    key: 'operator',
    width: 188,
    fixed: 'start',
    render: (_, op) => (
      <Flex vertical gap={3}>
        <Text strong>{op.isp || (op.asn ? 'نام اپراتور در دسترس نیست' : 'اپراتور نامشخص')}</Text>
        {op.asn > 0 && <Text type="secondary" dir="ltr">AS{op.asn}</Text>}
        {op.online_probes > 0 && <Tag color="success" style={{ alignSelf: 'start', margin: 0 }}>پروب آنلاین</Tag>}
        {op.probe_count > 0 && !op.online_probes && <Text type="secondary">پروب آفلاین</Text>}
      </Flex>
    ),
  }, ...routes.map((r) => ({
    key: r.id,
    width: 225,
    title: (
      <Flex vertical gap={2}>
        <Text strong>{r.name}</Text>
        <Text type="secondary">{variantLabel(r.variant)}</Text>
        <Text type="secondary" dir="ltr" style={{ overflowWrap: 'anywhere' }}>{r.protocol} · {r.transport} · {r.port}</Text>
        {r.destination && <Text dir="ltr" style={{ overflowWrap: 'anywhere' }}>{r.destination}</Text>}
      </Flex>
    ),
    render: (_: unknown, op: ConnectionOperator) => (
      <QualityCell route={r} operator={op} passive={passive.get(r.inbound_key + '/' + op.asn)} active={active.get(r.id + '/' + op.asn)} />
    ),
  }))]
  return <Table<ConnectionOperator> size="small" bordered rowKey="asn" columns={columns} dataSource={operators}
    scroll={{ x: 188 + 225 * routes.length }} pagination={{ pageSize: 12, hideOnSinglePage: true }} />
}

const statuses = {
  passed: { label: 'وصل شد', color: 'success' },
  unstable: { label: 'ناپایدار', color: 'warning' },
  failed: { label: 'وصل نشد', color: 'error' },
  unknown: { label: 'دادهٔ کافی نیست', color: 'default' },
}

const issues: Record<string, string> = {
  no_credential: 'حساب تست معرفی نشده',
  credential_pending: 'در انتظار بررسی حساب تست',
  credential_unavailable: 'حساب تست در 3x-ui در دسترس نیست',
  unsupported_config: 'قالب کانفیگ برای تست آماده نیست',
}
const reasons: Record<string, string> = {
  lease_expired: 'پروب نتیجه‌ای نفرستاد', runner: 'خطا در اجرای تست', verifier: 'پاسخ مقصد تست قابل تأیید نبود', probe_revoked: 'پروب حذف شد',
}

function QualityCell({ route, operator, passive, active }: {
  route: ConnectionRoute; operator: ConnectionOperator; passive?: PassiveConnection; active?: ActiveConnection
}) {
  const status = statuses[active?.status ?? 'unknown']
  const issue = !operator.asn ? 'اپراتور قابل تشخیص نیست'
    : route.issue ? issues[route.issue] ?? 'مسیر برای تست آماده نیست'
    : !operator.online_probes ? (operator.probe_count ? 'پروب آفلاین است' : 'پروب ثبت نشده')
    : active?.reason ? reasons[active.reason] : undefined
  const observed = (active?.passed ?? 0) + (active?.failed ?? 0) + (active?.unknown ?? 0)
  return (
    <Flex vertical gap={3}>
      <Text>{passive?.accepted ? count(passive.accepted) + ' اتصال پذیرفته‌شده' : 'بدون اتصال مشاهده‌شده'}</Text>
      {passive?.quality === 'good' || passive?.quality === 'poor' ? (
        <Text type={passive.quality === 'poor' ? 'warning' : 'secondary'}>
          کیفیت TCP {passive.quality === 'poor' ? 'پایین' : 'خوب'} · {count(Math.round(passive.rtt_ms))} ms · {passive.retrans_pct.toLocaleString('fa-IR')}٪ ارسال مجدد
        </Text>
      ) : passive?.tcp_at ? <Text type="secondary">نمونهٔ TCP کم است</Text> : null}
      <Flex wrap gap={4} style={{ marginTop: 4 }}>
        <Tag color={issue ? 'default' : status.color} style={{ margin: 0 }}>{issue ? statuses.unknown.label : status.label}</Tag>
        {active?.pending && <Tag color="processing" style={{ margin: 0 }}>در حال تست</Tag>}
      </Flex>
      {issue && <Text type="secondary">{issue}</Text>}
      {observed > 0 && <Text type="secondary">{count(active?.passed ?? 0)} موفق · {count(active?.failed ?? 0)} ناموفق · {count(active?.unknown ?? 0)} نامشخص</Text>}
      {active?.last_test && <Text type="secondary">{fmtDate(active.last_test)}{active.latency_ms ? ' · ' + count(active.latency_ms) + ' ms' : ''}</Text>}
    </Flex>
  )
}

function ConnectionCredentials({ onClose, serverPath, reportKey, entries }: {
  onClose: () => void; serverPath: string; reportKey: readonly unknown[]; entries: ConnectionQualityReport['credentials']
}) {
  const [port, setPort] = useState(entries[0]?.port)
  const [email, setEmail] = useState('')
  const save = useAction(({ port, email }: { port: number; email: string }) => put(serverPath + '/inbounds/' + port, { email }), {
    success: 'حساب تست در خواندن بعدی بررسی می‌شود', invalidate: [reportKey], onSuccess: onClose,
  })
  const configured = entries.some((row) => row.port === port && row.configured)
  return (
    <Modal open title="حساب اختصاصی تست" onCancel={onClose} footer={null}>
      <Text type="secondary">نام یا ایمیل حساب کم‌حجم مخصوص پایش را که در 3x-ui روی این Inbound فعال است، وارد کنید.</Text>
      <Form layout="vertical" style={{ marginTop: 12 }} onFinish={() => { if (port && email.trim()) save.mutate({ port, email: email.trim() }) }}>
        <Form.Item label="اینباند">
          <Select aria-label="اینباند" value={port} onChange={(p) => { setPort(p); setEmail('') }}
            options={entries.map((r) => ({ value: r.port, label: r.name + ' · ' + r.port + (r.configured ? ' · ثبت‌شده' : '') }))} />
        </Form.Item>
        <Form.Item label="نام حساب در 3x-ui" htmlFor="connection-test-email">
          <Input id="connection-test-email" dir="ltr" value={email} autoComplete="off" onChange={(e) => setEmail(e.target.value)} maxLength={128} />
        </Form.Item>
        <Space wrap>
          <Button type="primary" htmlType="submit" disabled={!port || !email.trim()} loading={save.isPending}>ذخیره</Button>
          {configured && <Popconfirm title="حساب تست این Inbound حذف شود؟" onConfirm={() => { if (port) save.mutate({ port, email: '' }) }}>
            <Button danger disabled={save.isPending}>حذف حساب تست</Button>
          </Popconfirm>}
        </Space>
      </Form>
    </Modal>
  )
}

function ConnectionProbes({ onClose, reportKey }: { onClose: () => void; reportKey: readonly unknown[] }) {
  const [token, setToken] = useState('')
  const [form] = Form.useForm<{ name: string; asn: number }>()
  const probes = useQuery({ queryKey: probeKey, queryFn: () => get<ConnectionProbe[]>(probePath), refetchInterval: 30_000 })
  const create = useAction((values: { name: string; asn: number }) => post<{ token: string }>(probePath, values), {
    invalidate: [probeKey, reportKey], onSuccess: (reply) => { setToken(reply.token); form.resetFields() },
  })
  const remove = useAction((id: number) => del(probePath + '/' + id), { invalidate: [probeKey, reportKey] })
  return (
    <Modal open title="پروب‌های اپراتورها" width={660} onCancel={onClose} footer={null}>
      <Flex vertical gap={16}>
        <Form form={form} layout="vertical" onFinish={(values) => create.mutate({ ...values, name: values.name.trim() })}>
          <Flex wrap align="end" gap={8}>
            <Form.Item name="name" label="نام دستگاه" rules={[{ required: true, whitespace: true }]} style={{ flex: 2, minWidth: 154, marginBottom: 0 }}>
              <Input maxLength={128} />
            </Form.Item>
            <Form.Item name="asn" label="شمارهٔ ASN" rules={[{ required: true }]} style={{ flex: 1, minWidth: 115, marginBottom: 0 }}>
              <InputNumber min={1} max={4294967295} precision={0} style={{ width: '100%' }} />
            </Form.Item>
            <Button type="primary" htmlType="submit" loading={create.isPending}>ثبت پروب</Button>
          </Flex>
        </Form>
        {token && (
          <Alert type="success" showIcon title="توکن پروب"
            description={<Flex vertical gap={4}><Text>توکن فقط همین‌جا نمایش داده می‌شود. آن را به برنامهٔ پروب بدهید.</Text>
              <Text dir="ltr" copyable={{ text: token }} style={{ overflowWrap: 'anywhere' }}>{token}</Text></Flex>} />
        )}
        {probes.isError && <Alert type="error" showIcon title="خواندن فهرست پروب‌ها ناموفق بود" />}
        <Table<ConnectionProbe> size="small" rowKey="id" loading={probes.isLoading} dataSource={probes.data ?? []} scroll={{ x: 450 }}
          pagination={{ pageSize: 6, hideOnSinglePage: true }} columns={[
            { title: 'نام دستگاه', dataIndex: 'name' },
            { title: 'اپراتور', render: (_, p) => <Text>{p.isp && p.isp + ' · '}<bdi>AS{p.asn}</bdi></Text> },
            { title: 'آخرین تماس', render: (_, p) => p.last_seen ? timeAgo(p.last_seen) : 'در انتظار اولین تماس' },
            { title: 'دسترسی', render: (_, p) => (
              <Popconfirm title="دسترسی این پروب لغو شود؟" onConfirm={() => remove.mutate(p.id)}>
                <Button type="link" danger size="small" disabled={remove.isPending}>لغو دسترسی</Button>
              </Popconfirm>
            ) },
          ]} />
      </Flex>
    </Modal>
  )
}
