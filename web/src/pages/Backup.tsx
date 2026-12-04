import { useEffect, useState } from 'react'
import { Alert, App, Button, Card, Checkbox, Col, Descriptions, Flex, Form, Input, InputNumber, Result, Row, Select, Spin, Switch, Table, Tag, Typography, Upload } from 'antd'
import { CloudDownloadOutlined, CloudUploadOutlined, InboxOutlined, SaveOutlined, SendOutlined } from '@ant-design/icons'
import { useQuery } from '@tanstack/react-query'
import { postBlob, postForm } from '../api/client'
import { get, keys, post, put, useAction, useProviderTypes, useSettings } from '../api/hooks'
import { fmtDate } from '../lib/format'
import { PageHeader } from '../components/PageHeader'

type Summary = {
  format: number
  app_version: string
  commit: string
  created: string
  history: boolean
  ssh_key: boolean
  encrypted: boolean
  counts: Record<string, number>
  providers: ProviderSummary[]
}

type CredentialGroup = { type: string; accounts: number }
type ProviderSummary = CredentialGroup & { credentials: number; ssh_keys: number }

const tableLabels: Record<string, string> = {
  admin_users: 'ادمین‌ها',
  provider_accounts: 'ارائه‌دهنده‌ها',
  locations: 'لوکیشن‌ها',
  servers: 'سرورها',
  ip_addresses: 'استخر IP',
  inbound_stats: 'آمار اینباندها',
  xray_templates: 'تمپلیت Xray',
  inbound_templates: 'اینباندهای تمپلیت',
  settings: 'تنظیمات',
  destinations: 'مقصدهای vpn-pannel',
  cloudflare_accounts: 'اکانت‌های کلودفلر',
  certificates: 'گواهی‌ها',
  clean_ips: 'IP تمیز',
  clean_ip_sources: 'منابع IP تمیز',
  cdn_addons: 'افزونه‌های CDN',
  smart_profiles: 'کانفیگ‌های هوشمند',
  smart_rules: 'قوانین هوشمند',
  smart_uploads: 'آپلودهای هوشمند',
  ads_server_policies: 'سیاست‌های سرور ادز',
  ads_destination_syncs: 'همگام‌سازی مقصدهای ادز',
  node_uploads: 'آپلود نودها',
  balancer_modes: 'حالت‌های بالانسر',
  location_groups: 'گروه‌های لوکیشن',
  panel_cleanups: 'پاک‌سازی‌های در انتظار پنل',
  connection_monitors: 'مانیتورهای اتصال',
  connection_credentials: 'اعتبارنامه‌های مانیتور اتصال',
  connection_probes: 'پروب‌های اتصال',
  connection_routes: 'مسیرهای اتصال',
  connection_samples: 'نمونه‌های اتصال',
  connection_tests: 'تست‌های اتصال',
  jobs: 'کارها',
  job_logs: 'لاگ کارها',
  check_runs: 'چک‌ها',
  check_probes: 'نتایج چک',
  client_ips: 'IP کاربران',
  ip_geos: 'موقعیت IPها',
}

function useBackupProviderNames() {
  const { data } = useProviderTypes()
  return (type: string) => data?.find((item) => item.type === type)?.name ?? (type === 'cloudflare' ? 'Cloudflare' : type)
}

function save(blob: Blob, name: string) {
  const url = URL.createObjectURL(blob)
  const a = document.createElement('a')
  a.href = url
  a.download = name
  document.body.appendChild(a)
  a.click()
  a.remove()
  setTimeout(() => URL.revokeObjectURL(url), 5000)
}

export function Backup() {
  const [restoreId, setRestoreId] = useState('')
  if (restoreId) return <Restarting id={restoreId} onBack={() => setRestoreId('')} />
  return (
    <>
      <PageHeader title="بکاپ و بازیابی" subtitle="انتقال داده‌ها و تنظیمات پنل، حساب‌های AWS و سایر ارائه‌دهنده‌ها، کلودفلر، کلیدها و تاریخچه" />
      <Row gutter={[16, 16]}>
        <Col xs={24} lg={12}><ExportCard /></Col>
        <Col xs={24} lg={12}><ImportCard onRestart={setRestoreId} /></Col>
        <Col xs={24}><CredentialsCard /></Col>
        <Col xs={24}><TelegramCard /></Col>
      </Row>
    </>
  )
}

function BackupPasswordFields() {
  const pw = Form.useWatch('password')
  return (
    <>
      <Form.Item name="password" label="رمز فایل (اختیاری)">
        <Input.Password dir="ltr" autoComplete="new-password" />
      </Form.Item>
      {pw && (
        <Form.Item name="confirm" label="تکرار رمز" dependencies={['password']} rules={[({ getFieldValue }) => ({
          validator: (_, v) => (v === getFieldValue('password') ? Promise.resolve() : Promise.reject(new Error('رمزها یکی نیستند'))),
        })]}>
          <Input.Password dir="ltr" autoComplete="new-password" />
        </Form.Item>
      )}
    </>
  )
}

function ExportCard() {
  const { message } = App.useApp()
  const [form] = Form.useForm<{ password?: string; confirm?: string; history: boolean }>()
  const [busy, setBusy] = useState(false)
  const run = async (v: { password?: string; history: boolean }) => {
    setBusy(true)
    try {
      const { blob, name } = await postBlob('/backup/export', { password: v.password ?? '', history: v.history })
      save(blob, name)
      message.success('فایل بکاپ دانلود شد')
    } catch (e) {
      message.error((e as Error).message)
    } finally {
      setBusy(false)
    }
  }
  const pw = Form.useWatch('password', form)
  return (
    <Card title={<><CloudDownloadOutlined /> بکاپ کامل پنل</>}>
      <Form name="panel-backup" form={form} layout="vertical" initialValues={{ history: true }} onFinish={run}>
        <BackupPasswordFields />
        {!pw && <Alert type="warning" showIcon style={{ marginBottom: 16 }} message="بدون رمز، همه کلیدهای API، توکن‌ها، رمزها و کلید SSH پنل در فایل خوانا هستند. فایل را جای امن نگه دارید." />}
        <Form.Item name="history" valuePropName="checked">
          <Checkbox>شامل تاریخچهٔ کارها، لاگ‌ها، بررسی‌ها و اتصال‌ها</Checkbox>
        </Form.Item>
        <Button type="primary" htmlType="submit" icon={<CloudDownloadOutlined />} loading={busy}>دانلود بکاپ</Button>
      </Form>
    </Card>
  )
}

function CredentialsCard() {
  const { message } = App.useApp()
  const [form] = Form.useForm<{ types?: string[]; password?: string; confirm?: string }>()
  const pw = Form.useWatch('password', form)
  const [busy, setBusy] = useState(false)
  const providerName = useBackupProviderNames()
  const groups = useQuery({ queryKey: ['backup', 'credential-groups'], queryFn: () => get<CredentialGroup[]>('/backup/credentials') })

  const run = async (v: { types?: string[]; password?: string }) => {
    setBusy(true)
    try {
      const { blob, name } = await postBlob('/backup/credentials', { types: v.types, password: v.password ?? '' })
      save(blob, name)
      message.success('فایل ZIP دانلود شد')
    } catch (e) {
      message.error((e as Error).message)
    } finally {
      setBusy(false)
    }
  }
  return (
    <Card title={<><CloudDownloadOutlined /> خروجی ZIP کلیدهای ارائه‌دهنده‌ها</>}>
      <Typography.Paragraph type="secondary">
        هر نوع ارائه‌دهنده یک فایل JSON جدا دارد. فایل‌ها شامل کلیدهای API، توکن‌ها و کلیدهای SSH ذخیره‌شده برای سرورهای همان ارائه‌دهنده‌اند. برای بازیابی کل پنل از فایل .msbk استفاده کنید.
      </Typography.Paragraph>
      <Form name="provider-backup" form={form} layout="vertical" onFinish={run}>
        <Form.Item name="types" label="ارائه‌دهنده‌ها">
          <Select mode="multiple" allowClear placeholder="همهٔ ارائه‌دهنده‌های دارای حساب"
            loading={groups.isLoading} options={(groups.data ?? []).map((group) => ({
              value: group.type, label: `${providerName(group.type)} (${group.accounts} حساب)`,
            }))} />
        </Form.Item>
        <BackupPasswordFields />
        {groups.isError && <Alert type="error" showIcon style={{ marginBottom: 16 }} message="بارگیری فهرست ارائه‌دهنده‌ها ناموفق بود" action={<Button onClick={() => groups.refetch()}>تلاش دوباره</Button>} />}
        {groups.data?.length === 0 && <Alert type="info" showIcon style={{ marginBottom: 16 }} message="حسابی برای خروجی گرفتن ثبت نشده است" />}
        {!pw && <Alert type="warning" showIcon style={{ marginBottom: 16 }} message="با رمز، محتوای فایل‌های ZIP با AES-256 رمزنگاری می‌شود. بدون رمز، کلیدها قابل خواندن‌اند." />}
        <Button type="primary" htmlType="submit" icon={<CloudDownloadOutlined />} loading={busy} disabled={!groups.data?.length}>دانلود ZIP کلیدها</Button>
      </Form>
    </Card>
  )
}

function ImportCard({ onRestart }: { onRestart: (id: string) => void }) {
  const { message, modal } = App.useApp()
  const [file, setFile] = useState<File | null>(null)
  const [password, setPassword] = useState('')
  const [summary, setSummary] = useState<Summary | null>(null)
  const [needPw, setNeedPw] = useState(false)
  const [busy, setBusy] = useState(false)
  const providerName = useBackupProviderNames()

  const form = () => {
    const f = new FormData()
    if (file) f.append('file', file)
    f.append('password', password)
    return f
  }

  const inspect = async () => {
    if (!file) return
    setBusy(true)
    try {
      setSummary(await postForm<Summary>('/backup/inspect', form()))
    } catch (e) {
      const msg = (e as Error).message
      if (msg.includes('رمز')) setNeedPw(true)
      setSummary(null)
      message.error(msg)
    } finally {
      setBusy(false)
    }
  }

  const doImport = () => modal.confirm({
    title: 'بازیابی بکاپ',
    content: 'داده‌های فعلی پنل با این بکاپ جایگزین می‌شوند و پنل ری‌استارت می‌شود. پیش از بازیابی، یک بکاپ کامل از داده‌های فعلی در پوشه data/backups-panel ذخیره می‌شود.',
    okText: 'جایگزین کن',
    okButtonProps: { danger: true },
    cancelText: 'انصراف',
    onOk: async () => {
      try {
        const { restore_id } = await postForm<{ restore_id: string }>('/backup/import', form())
        onRestart(restore_id)
      } catch (e) {
        message.error((e as Error).message)
        throw e
      }
    },
  })

  const rows = summary ? Object.entries(summary.counts)
    .map(([k, n]) => ({ key: k, name: tableLabels[k] ?? k, n }))
    .sort((a, b) => a.name.localeCompare(b.name, 'fa')) : []

  return (
    <Card title={<><CloudUploadOutlined /> بازیابی از بکاپ</>}>
      <Flex vertical gap={12}>
        <Upload.Dragger
          accept=".msbk,.gz,.json" maxCount={1} showUploadList={!!file} disabled={busy}
          fileList={file ? [{ uid: '1', name: file.name, status: 'done' }] : []}
          beforeUpload={(f) => { setFile(f); setSummary(null); setNeedPw(false); return false }}
          onRemove={() => { setFile(null); setSummary(null); setNeedPw(false) }}
        >
          <p className="ant-upload-drag-icon"><InboxOutlined /></p>
          <p className="ant-upload-text">فایل بکاپ (.msbk) را اینجا بکشید یا کلیک کنید</p>
          <p className="ant-upload-hint">حداکثر حجم فایل ۶۰ مگابایت</p>
        </Upload.Dragger>
        <Input.Password dir="ltr" aria-label="رمز فایل بکاپ" placeholder="رمز فایل (اگر دارد)" value={password}
          disabled={busy} status={needPw ? 'error' : undefined}
          onChange={(e) => { setPassword(e.target.value); setNeedPw(false); setSummary(null) }} onPressEnter={inspect} autoComplete="off" />
        <Button icon={<SaveOutlined />} disabled={!file} loading={busy} onClick={inspect}>بررسی فایل</Button>
        {summary && (
          <>
            <Descriptions size="small" column={1} bordered items={[
              { key: 'c', label: 'تاریخ بکاپ', children: fmtDate(summary.created) },
              { key: 'v', label: 'نسخه پنل', children: <span dir="ltr">{summary.app_version}{summary.commit ? ` (${summary.commit.slice(0, 7)})` : ''}</span> },
              { key: 'e', label: 'رمزنگاری', children: summary.encrypted ? <Tag color="green">دارد</Tag> : <Tag>ندارد</Tag> },
              { key: 's', label: 'کلید SSH پنل', children: summary.ssh_key ? <Tag color="green">دارد</Tag> : <Tag color="orange">ندارد</Tag> },
              { key: 'h', label: 'تاریخچه', children: summary.history ? 'دارد' : 'ندارد' },
            ]} />
            {!!summary.providers?.length && (
              <Table size="small" rowKey="type" pagination={false} dataSource={summary.providers} columns={[
                { title: 'ارائه‌دهنده', dataIndex: 'type', render: providerName },
                { title: 'حساب', dataIndex: 'accounts' },
                { title: 'حساب دارای کلید یا توکن', dataIndex: 'credentials' },
                { title: 'کلید SSH سرور', dataIndex: 'ssh_keys' },
              ]} />
            )}
            <Table size="small" pagination={false} dataSource={rows}
              columns={[{ title: 'بخش', dataIndex: 'name' }, { title: 'تعداد', dataIndex: 'n', width: 90 }]} />
            <Button danger type="primary" icon={<CloudUploadOutlined />} onClick={doImport}>جایگزینی اطلاعات پنل با این بکاپ</Button>
          </>
        )}
      </Flex>
    </Card>
  )
}

function TelegramCard() {
  const { data } = useSettings()
  const [form] = Form.useForm()
  useEffect(() => {
    if (!data) return
    form.setFieldsValue({
      enabled: data['backup.telegram'] === 'true',
      interval: Number(data['backup.interval_hours'] || 24),
      history: data['backup.history'] === 'true',
      password: data['backup.password'],
    })
  }, [data, form])
  const saveS = useAction((v: { enabled: boolean; interval: number; history: boolean; password?: string }) => put('/settings', {
    'backup.telegram': String(v.enabled),
    'backup.interval_hours': String(v.interval ?? 24),
    'backup.history': String(v.history),
    'backup.password': v.password ?? '',
  }), { success: 'ذخیره شد', invalidate: [keys.settings] })
  const sendNow = useAction(() => post('/backup/telegram'), { success: 'بکاپ به تلگرام ارسال شد', invalidate: [keys.settings] })
  const pw = Form.useWatch('password', form)
  const last = data?.['backup.last_at']

  return (
    <Card title={<><SendOutlined /> بکاپ خودکار به تلگرام</>}
      extra={<Button icon={<SendOutlined />} loading={sendNow.isPending} onClick={() => sendNow.mutate()}>ارسال الان</Button>}>
      <Typography.Paragraph type="secondary">
        فایل بکاپ به Chat IDهای مجاز ربات فرستاده می‌شود. آخرین ارسال {last ? fmtDate(last) : '—'}
      </Typography.Paragraph>
      <Form name="telegram-backup" form={form} layout="vertical" onFinish={(v) => saveS.mutate(v)}>
        <Row gutter={16}>
          <Col xs={24} md={6}><Form.Item name="enabled" label="فعال" valuePropName="checked"><Switch /></Form.Item></Col>
          <Col xs={24} md={6}><Form.Item name="interval" label="هر چند ساعت"><InputNumber min={1} max={720} style={{ width: '100%' }} /></Form.Item></Col>
          <Col xs={24} md={6}><Form.Item name="history" label="شامل تاریخچه" valuePropName="checked"><Switch /></Form.Item></Col>
          <Col xs={24} md={6}><Form.Item name="password" label="رمز فایل"><Input.Password dir="ltr" autoComplete="new-password" /></Form.Item></Col>
        </Row>
        {!pw && <Alert type="warning" showIcon style={{ marginBottom: 16 }} message="بدون رمز، کلیدها و توکن‌ها در فایلی که به تلگرام می‌رود خوانا هستند. تعیین رمز توصیه می‌شود." />}
        <Button type="primary" htmlType="submit" icon={<SaveOutlined />} loading={saveS.isPending}>ذخیره</Button>
      </Form>
    </Card>
  )
}

function Restarting({ id, onBack }: { id: string; onBack: () => void }) {
  const [status, setStatus] = useState<'pending' | 'applied' | 'failed' | 'unknown'>('pending')
  useEffect(() => {
    const abort = new AbortController()
    const deadline = Date.now() + 120_000
    let timer: ReturnType<typeof setTimeout>
    const poll = async () => {
      if (Date.now() >= deadline) {
        setStatus('unknown')
        return
      }
      try {
        const r = await fetch('/api/v1/backup/status', {
          method: 'POST', cache: 'no-store',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ restore_id: id }),
          signal: AbortSignal.any([abort.signal, AbortSignal.timeout(6000)]),
        })
        if (r.ok) {
          const result = await r.json()
          if (result.status === 'applied' || result.status === 'failed') {
            setStatus(result.status)
            if (result.status === 'applied') timer = setTimeout(() => window.location.assign('/'), 1500)
            return
          }
        }
      } catch {
        // The panel may be restarting.
      }
      if (!abort.signal.aborted) timer = setTimeout(poll, 2000)
    }
    timer = setTimeout(poll, 2000)
    return () => { abort.abort(); clearTimeout(timer) }
  }, [id])

  if (status === 'failed' || status === 'unknown') return (
    <Result status={status === 'failed' ? 'error' : 'warning'}
      title={status === 'failed' ? 'بازیابی بکاپ ناموفق بود' : 'نتیجهٔ بازیابی هنوز مشخص نیست'}
      subTitle={status === 'failed' ? 'فایل بازیابی ناموفق در پوشهٔ داده‌های پنل با نام restore.failed ذخیره شده است.' : 'پنل در زمان انتظار نتیجهٔ بازیابی را گزارش نکرد.'}
      extra={<Button onClick={onBack}>بازگشت به بکاپ و بازیابی</Button>}
    />
  )
  return (
    <Result
      icon={status === 'pending' ? <Spin size="large" /> : undefined}
      status={status === 'applied' ? 'success' : 'info'}
      title={status === 'applied' ? 'بکاپ بازیابی شد' : 'در حال ری‌استارت پنل و اعمال بکاپ…'}
      subTitle={status === 'applied' ? 'صفحه دوباره بارگذاری می‌شود. اگر حساب ادمین بکاپ متفاوت است، دوباره وارد شوید.' : undefined}
    />
  )
}
