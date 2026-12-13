import { useEffect, useState, type ReactNode } from 'react'
import { Alert, Button, Card, Col, Flex, Form, Input, Modal, Row, Select, Skeleton, Switch, Tag, Tooltip, Typography } from 'antd'
import { ApiOutlined, DeleteOutlined, EditOutlined, PlusOutlined, ReloadOutlined, WarningOutlined } from '@ant-design/icons'
import { useQueryClient } from '@tanstack/react-query'
import { del, keys, post, put, useAction, useMeta, usePlans, useProviderBilling, useProviderTypes, useProviders, useRegions } from '../api/hooks'
import { api, get } from '../api/client'
import type { Job, ProviderAccount, ProviderBilling } from '../api/types'
import { isAWSProvider } from '../lib/aws'
import { useOpenJob } from '../components/JobViewer'
import { CostBar } from '../components/CostBar'
import { LightsailNetworkProfileModal } from '../components/LightsailNetwork'
import { PageHeader } from '../components/PageHeader'
import { ConfirmButton } from '../components/ConfirmButton'
import { EmptyState } from '../components/EmptyState'
import { CopyText } from '../components/CopyText'
import { rotateMethod } from '../lib/labels'
import { money } from '../lib/format'

/** ProviderCost shows the account's spend this month, read from the provider. */
function ProviderCost({ id }: { id: number }) {
  const qc = useQueryClient()
  const { data, isLoading } = useProviderBilling(id)
  const [refreshing, setRefreshing] = useState(false)
  const refresh = async () => {
    setRefreshing(true)
    try {
      qc.setQueryData(['providers', id, 'billing'], await get<ProviderBilling>(`/providers/${id}/billing?refresh=1`))
    } catch { /* the card keeps the last figure */ } finally {
      setRefreshing(false)
    }
  }
  let body: ReactNode
  if (isLoading) body = <Skeleton.Input active size="small" />
  else if (!data?.supported) body = <Typography.Text type="secondary">هزینه: این ارائه‌دهنده پشتیبانی نمی‌شود</Typography.Text>
  else if (data.error) {
    body = (
      <Tooltip title={<span dir="ltr">{data.error}</span>}>
        <Typography.Text type="warning"><WarningOutlined /> هزینه در دسترس نیست</Typography.Text>
      </Tooltip>
    )
  } else body = <CostBar spent={data.spent ?? 0} credit={data.credit} currency={data.currency} estimated={data.estimated} />
  return (
    <Flex gap={6} align="start" style={{ borderTop: '1px dashed rgba(128,128,128,.25)', paddingTop: 6 }}>
      <div style={{ flex: 1, minWidth: 0 }}>{body}</div>
      <Tooltip title="خواندن دوباره از ارائه‌دهنده">
        <Button type="text" size="small" icon={<ReloadOutlined />} loading={refreshing} onClick={refresh} />
      </Tooltip>
    </Flex>
  )
}

export function Providers() {
  const { data, isLoading } = useProviders()
  const meta = useMeta()
  const [editing, setEditing] = useState<ProviderAccount | 'new' | null>(null)
  const [purging, setPurging] = useState<ProviderAccount | null>(null)
  const [networkAccount, setNetworkAccount] = useState<ProviderAccount | null>(null)
  const [confirmation, setConfirmation] = useState('')
  const openJob = useOpenJob()
  const purgeAWS = useAction(({ id, name }: { id: number; name: string }) =>
    api<Job[]>(`/providers/${id}`, { method: 'DELETE', body: { confirm: name } }), {
    success: 'حذف حساب AWS در صف قرار گرفت', invalidate: [keys.providers, keys.servers],
    onSuccess: (jobs) => { setPurging(null); if (jobs[0]) openJob(jobs[0].id) },
  })
  const test = useAction((id: number) => post(`/providers/${id}/test`), { success: 'اتصال برقرار است' })
  const remove = useAction((id: number) => del(`/providers/${id}`), { success: 'حذف در صف قرار گرفت', invalidate: [keys.providers] })

  return (
    <>
      <PageHeader
        title="ارائه‌دهنده‌ها"
        subtitle="حساب‌های API برای خرید سرور pay-as-you-go"
        extra={<Button type="primary" icon={<PlusOutlined />} onClick={() => setEditing('new')}>افزودن حساب</Button>}
      />
      {meta.data && (
        <Alert type="info" showIcon style={{ marginBottom: 16 }} title="کلید SSH این پنل به‌طور خودکار روی هر سرور نصب می‌شود"
          description={<CopyText text={meta.data.ssh_public_key} maxWidth="100%" />} />
      )}
      {isLoading ? <Skeleton active /> : !data?.length ? (
        <EmptyState text="هنوز حسابی اضافه نشده" action={<Button type="primary" onClick={() => setEditing('new')}>افزودن حساب</Button>} />
      ) : (
        <Row gutter={[12, 12]}>
          {data.map((a) => (
            <Col xs={24} md={12} xl={8} key={a.id}>
              <Card
                size="small"
                title={<Flex gap={8} align="center"><ApiOutlined />{a.name}</Flex>}
                extra={a.enabled ? <Tag color="success">فعال</Tag> : <Tag>غیرفعال</Tag>}
                actions={[
                  <Button key="t" type="text" size="small" loading={test.isPending && test.variables === a.id} onClick={() => test.mutate(a.id)}>تست</Button>,
                  <Button key="e" type="text" size="small" icon={<EditOutlined />} onClick={() => setEditing(a)}>ویرایش</Button>,
                  isAWSProvider(a.type)
                    ? <Button key="d" size="small" type="text" danger icon={<DeleteOutlined />} onClick={() => { setConfirmation(''); setPurging(a) }}>حذف</Button>
                    : <ConfirmButton key="d" type="text" size="small" danger icon={<DeleteOutlined />} confirm={a.server_count ? `این حساب و ${a.server_count} سرورش (از ارائه‌دهنده، DNS و پنل‌های مقصد) حذف شوند؟` : 'این حساب حذف شود؟'} onConfirm={() => remove.mutate(a.id)}>حذف</ConfirmButton>,
                ]}
              >
                <Flex vertical gap={6}>
                  <span><Typography.Text type="secondary">نوع: </Typography.Text>{a.type}</span>
                  <span><Typography.Text type="secondary">پیش‌فرض: </Typography.Text><span dir="ltr">{a.default_region || '—'} / {a.default_plan || '—'}</span></span>
                  <span><Typography.Text type="secondary">تعویض IP: </Typography.Text>{rotateMethod[a.capabilities?.rotate_method] ?? '—'}</span>
                  <span><Typography.Text type="secondary">سرورها: </Typography.Text>{a.server_count}</span>
                  {a.type === 'aws_lightsail' && <Button size="small" style={{ alignSelf: 'start' }}
                    onClick={() => setNetworkAccount(a)}>پروفایل شبکه</Button>}
                  {!isAWSProvider(a.type) && <ProviderCost id={a.id} />}
                </Flex>
              </Card>
            </Col>
          ))}
        </Row>
      )}
      <Modal open={!!purging} title="حذف حساب و Instanceهای متصل AWS" okText="حذف حساب و سرورها" cancelText="انصراف"
        onCancel={() => setPurging(null)} confirmLoading={purgeAWS.isPending}
        okButtonProps={{ danger: true, disabled: !purging || confirmation !== purging.name }}
        onOk={() => purging && purgeAWS.mutate({ id: purging.id, name: confirmation })}>
        <Alert type="warning" showIcon title="این عملیات Instanceهای ثبت‌شده برای این حساب را در AWS حذف می‌کند." />
        <Form layout="vertical" style={{ marginTop: 16 }}>
          <Form.Item label={`برای تأیید، نام دقیق حساب «${purging?.name ?? ''}» را وارد کنید`}>
            <Input value={confirmation} onChange={(e) => setConfirmation(e.target.value)} autoComplete="off" />
          </Form.Item>
        </Form>
      </Modal>
      <ProviderModal account={editing} onClose={() => setEditing(null)} />
      {networkAccount && <LightsailNetworkProfileModal accountId={networkAccount.id} accountEnabled={networkAccount.enabled}
        open onClose={() => setNetworkAccount(null)} />}
    </>
  )
}

interface FormValues {
  name: string
  type: string
  credentials: Record<string, string>
  default_region?: string
  default_plan?: string
  default_image?: string
  country?: string
  enabled: boolean
  lightsail_static_ip_rotation?: boolean
}

function ProviderModal({ account, onClose }: { account: ProviderAccount | 'new' | null; onClose: () => void }) {
  const [form] = Form.useForm<FormValues>()
  const types = useProviderTypes()
  const isNew = account === 'new'
  const existing = account && account !== 'new' ? account : null
  const type = Form.useWatch('type', form)
  const staticIP = Form.useWatch('lightsail_static_ip_rotation', form)
  const region = Form.useWatch('default_region', form)
  const desc = types.data?.find((t) => t.type === type)
  const aws = isAWSProvider(type)
  const ovh = type === 'ovh'
  const regions = useRegions(aws ? undefined : existing?.id)
  const plans = usePlans(aws ? undefined : existing?.id, region)

  useEffect(() => {
    if (!account) return
    form.resetFields()
    if (existing) {
      const credentials = existing.type === 'ovh'
        ? { ...existing.credentials, endpoint: existing.credentials.endpoint || undefined }
        : existing.credentials
      form.setFieldsValue({ ...existing, credentials })
    }
  }, [account]) // eslint-disable-line react-hooks/exhaustive-deps

  const save = useAction((v: FormValues) => (existing ? put(`/providers/${existing.id}`, v) : post('/providers', v)), {
    success: 'ذخیره شد', invalidate: [keys.providers, keys.servers], onSuccess: onClose,
  })

  return (
    <Modal
      open={!!account}
      title={isNew ? 'افزودن حساب ارائه‌دهنده' : `ویرایش ${existing?.name}`}
      okText="اعتبارسنجی و ذخیره" cancelText="انصراف"
      onCancel={onClose}
      confirmLoading={save.isPending}
      onOk={() => form.validateFields().then((v) => save.mutate(v))}
      destroyOnHidden
    >
      <Form form={form} layout="vertical" initialValues={{ enabled: true, type: 'hetzner', lightsail_static_ip_rotation: false }} requiredMark={false}>
        <Form.Item name="type" label="ارائه‌دهنده" rules={[{ required: true }]}>
          <Select disabled={!isNew} options={types.data?.map((t) => ({ value: t.type, label: t.name }))} />
        </Form.Item>
        {desc && (
          <Typography.Paragraph type="secondary" style={{ fontSize: 12 }}>
            روش تعویض IP: {rotateMethod[type === 'aws_lightsail' && staticIP ? 'lightsail_static_ip' : desc.capabilities.rotate_method]}{desc.capabilities.can_keep_old_ip ? ' · امکان نگه‌داری IP قبلی' : ''} ·{' '}
            <a href={desc.docs} target="_blank" rel="noreferrer">مستندات API</a>
          </Typography.Paragraph>
        )}
        <Form.Item name="name" label="نام حساب" rules={[{ required: true, message: 'نام را وارد کنید' }]}>
          <Input placeholder="Hetzner اصلی" />
        </Form.Item>
        {desc?.fields.map((f) => (
          <Form.Item key={f.key} name={['credentials', f.key]} label={f.label} tooltip={f.hint}
            rules={[{ required: isNew && !f.optional, message: `${f.label} لازم است` }]}>
            {ovh && f.key === 'endpoint' ? <Select placeholder="ovh-eu" options={
              [...new Set(['ovh-eu', 'ovh-ca', 'ovh-us', existing?.credentials.endpoint].filter((v): v is string => !!v))]
                .map((value) => ({ value, label: value }))
            } /> : f.secret ? <Input.Password dir="ltr" autoComplete="off" placeholder={existing ? 'بدون تغییر' : ''} /> : <Input dir="ltr" />}
          </Form.Item>
        ))}
        {ovh && <Typography.Paragraph type="secondary">
          برای ساخت کلید، endpoint حساب OVHcloud را انتخاب کنید. در Consumer Key برای پروژهٔ خود دسترسی خواندن پروژه،
          مناطق، پلن‌ها، ایمیج‌ها، کلیدهای SSH و ماشین‌ها را بدهید. ساخت کلید SSH و ساخت و حذف ماشین هم دسترسی نوشتن
          می‌خواهد. خواندن <bdi>/me</bdi> برای قیمت و <bdi>/usage/current</bdi> برای هزینهٔ پروژه استفاده می‌شود.
        </Typography.Paragraph>}
        <Row gutter={12}>
          {!aws && <>
          <Col xs={24} sm={12}>
            <Form.Item name="default_region" label="منطقه پیش‌فرض">
              {existing ? (
                <Select allowClear showSearch={{ optionFilterProp: 'label' }} loading={regions.isLoading}
                  options={regions.data?.map((r) => ({ value: r.id, label: r.name }))} />
              ) : <Input dir="ltr" placeholder="fsn1" />}
            </Form.Item>
          </Col>
          <Col xs={24} sm={12}>
            <Form.Item name="default_plan" label="پلن پیش‌فرض">
              {existing ? (
                <Select allowClear showSearch={{ optionFilterProp: 'label' }} loading={plans.isLoading}
                  options={plans.data?.map((p) => ({ value: p.id, label: `${p.name} ${p.price_hourly_display || money(p.price_hourly)}` }))} />
              ) : <Input dir="ltr" placeholder="cx22" />}
            </Form.Item>
          </Col>
          <Col xs={24} sm={12}>
            <Form.Item name="default_image" label="ایمیج پیش‌فرض" tooltip={desc ? `خالی: ${desc.capabilities.default_image}` : undefined}>
              <Input dir="ltr" placeholder={desc?.capabilities.default_image} />
            </Form.Item>
          </Col>
          </>}
          <Col xs={24} sm={12}>
            <Form.Item name="country" label="کد کشور">
              <Input dir="ltr" maxLength={2} placeholder="DE" />
            </Form.Item>
          </Col>
        </Row>
        <Form.Item name="enabled" label="فعال" valuePropName="checked"><Switch /></Form.Item>
        {type === 'aws_lightsail' && (
          <Form.Item name="lightsail_static_ip_rotation" label="تعویض با Static IP" valuePropName="checked" preserve={false}>
            <Switch />
          </Form.Item>
        )}
      </Form>
    </Modal>
  )
}
