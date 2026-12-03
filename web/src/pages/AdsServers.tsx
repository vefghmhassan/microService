import { useState } from 'react'
import { Alert, Button, Card, Col, Flex, Modal, Row, Select, Spin, Switch, Tag, Typography } from 'antd'
import { SyncOutlined } from '@ant-design/icons'
import { useQuery } from '@tanstack/react-query'
import { get, post, put, useAction, useServers } from '../api/hooks'
import type { Job } from '../api/types'
import { serverStatus } from '../lib/labels'
import { adsModes } from '../components/DestinationsCard'

type Selection = { enabled: boolean; server_ids: number[]; revision: number }
type Destination = {
  id: number
  name: string
  ads_mode: string
  pending: boolean
  sync: { managed: boolean; configs: number; error: string } | null
}
type Preview = { id: number; name: string; configs: number; remove: number; error?: string }

const key = ['ads-servers'] as const

export function AdsServers() {
  const settings = useQuery({
    queryKey: key,
    queryFn: () => get<Selection & { destinations: Destination[] }>('/ads-servers'),
    refetchInterval: 4000,
  })
  const servers = useServers()
  const [draft, setDraft] = useState<Selection>()
  const [review, setReview] = useState<{ selection: Selection; panels: Preview[] }>()
  const current = draft ?? settings.data
  const preview = useAction(async (selection: Selection) => ({
    selection,
    panels: await post<Preview[]>('/ads-servers/preview', selection),
  }), { onSuccess: setReview })
  const save = useAction((selection: Selection) => put<Job>('/ads-servers', selection), {
    success: 'همگام‌سازی در صف قرار گرفت',
    invalidate: [key],
    onSuccess: () => {
      setDraft(undefined)
      setReview(undefined)
    },
  })
  const sync = useAction(() => post<Job>('/ads-servers/sync'), {
    success: 'همگام‌سازی در صف قرار گرفت',
    invalidate: [key],
  })

  if (settings.isError || servers.isError) {
    return <Alert type="error" showIcon title="خواندن تنظیمات سرورهای ادز ناموفق بود"
      action={<Button onClick={() => { void settings.refetch(); void servers.refetch() }}>تلاش دوباره</Button>} />
  }
  if (!settings.data || !current || !servers.data) return <Spin />

  const options = servers.data.filter((s) => s.role !== 'master' && s.status !== 'deleting' && s.status !== 'deleted')
    .map((s) => ({
      value: s.id,
      label: [s.name, s.ipv4 || s.ipv6, serverStatus[s.status]?.label].filter(Boolean).join(' · '),
    }))
  const available = new Set(options.map((o) => o.value))
  for (const id of current.server_ids) {
    if (!available.has(id)) options.push({ value: id, label: 'سرور حذف‌شده #' + id })
  }
  const missing = current.server_ids.some((id) => !available.has(id))
  const dirty = !!draft && (draft.enabled !== settings.data.enabled ||
    draft.server_ids.length !== settings.data.server_ids.length ||
    draft.server_ids.some((id) => !settings.data.server_ids.includes(id)))
  const busy = preview.isPending || save.isPending
  const stale = current.revision !== settings.data.revision

  return (
    <Flex vertical gap={16}>
      <Typography.Title level={3} style={{ margin: 0 }}>سرورهای ادز</Typography.Title>
      <Row gutter={[16, 16]}>
        <Col xs={24} xl={13}>
          <Card>
            <Flex vertical gap={16}>
              <Flex align="center" justify="space-between" gap={12}>
                <label htmlFor="ads-server-policy">انتشار ادز از سرورهای منتخب</label>
                <Switch id="ads-server-policy" checked={current.enabled} disabled={busy}
                  onChange={(enabled) => setDraft({ ...current, enabled })} />
              </Flex>
              <Typography.Text type="secondary">
                این لیست برای همهٔ پنل‌های فعال با حالت «تبلیغاتی» یا «هر دو» اعمال می‌شود. کانفیگ‌های معمولی طبق روال فعلی منتشر می‌شوند.
              </Typography.Text>
              <label htmlFor="ads-server-selection">سرورهای منتخب</label>
              <Select id="ads-server-selection" mode="multiple" options={options}
                showSearch={{ optionFilterProp: 'label' }} allowClear value={current.server_ids} disabled={busy}
                placeholder="نام یا آدرس سرور را جستجو کنید"
                onChange={(server_ids) => setDraft({ ...current, server_ids })} />
              {missing && <Alert showIcon type="warning" title="برای فعال‌سازی، سرورهای حذف‌شده را از لیست بردارید." />}
              {stale && <Alert showIcon type="warning" title="تنظیمات در جای دیگری تغییر کرده است."
                action={<Button onClick={() => setDraft(undefined)}>نمایش تنظیمات جدید</Button>} />}
              <Flex gap={8} wrap>
                <Button type="primary" disabled={!dirty || stale || !!(current.enabled && (!current.server_ids.length || missing))}
                  loading={busy} onClick={() => preview.mutate(current)}>پیش‌نمایش و ذخیره</Button>
                {dirty && <Button disabled={busy} onClick={() => setDraft(undefined)}>لغو تغییرات</Button>}
              </Flex>
            </Flex>
          </Card>
        </Col>
        <Col xs={24} xl={11}>
          <Card title="پنل‌های مقصد" extra={
            <Button icon={<SyncOutlined />} loading={sync.isPending} onClick={() => sync.mutate()}>همگام‌سازی</Button>
          }>
            <Flex vertical gap={16}>
              {settings.data.destinations.length === 0 && <Typography.Text type="secondary">
                پنل مقصد فعالی با حالت «تبلیغاتی» یا «هر دو» وجود ندارد.
              </Typography.Text>}
              {settings.data.destinations.map((d) => (
                <Flex key={d.id} vertical gap={4}>
                  <Flex justify="space-between" gap={8} wrap>
                    <Typography.Text strong>{d.name}</Typography.Text>
                    {d.sync?.error ? <Tag color="error">خطا</Tag> : d.pending ? <Tag color="processing">در انتظار اعمال</Tag>
                      : d.sync?.managed ? <Tag color="success">{d.sync.configs} کانفیگ ادز</Tag> : <Tag>روال فعلی پنل</Tag>}
                  </Flex>
                  <Typography.Text type="secondary">{adsModes.find((m) => m.value === d.ads_mode)?.label}</Typography.Text>
                  {d.sync?.error && <Typography.Text type="danger" style={{ overflowWrap: 'anywhere' }}>{d.sync.error}</Typography.Text>}
                  {d.sync?.managed && !d.pending && !d.sync.error && d.sync.configs === 0 &&
                    <Typography.Text type="warning">در حال حاضر ادز سالمی از سرورهای منتخب منتشر نشده است.</Typography.Text>}
                </Flex>
              ))}
            </Flex>
          </Card>
        </Col>
      </Row>
      <Modal title={review?.selection.enabled ? 'اعمال فهرست سرورهای ادز' : 'بازگشت به روال عادی ادز'}
        open={!!review} okText="ذخیره و همگام‌سازی" cancelText="انصراف" confirmLoading={save.isPending}
        onCancel={() => setReview(undefined)} onOk={() => review && save.mutate(review.selection)}
        okButtonProps={{ danger: !!review?.selection.enabled }}>
        {review?.selection.enabled ? (
          <Flex vertical gap={12}>
            <Typography.Text>
              ادزهای خارج از فهرست، از جمله ادزهای دستی، در پنل مقصد حذف یا غیرفعال می‌شوند. نسخه‌های هوشمند و بالانسر فقط از سرورهای منتخب ساخته می‌شوند.
            </Typography.Text>
            {review.panels.map((p) => p.error ? <Alert key={p.id} type="warning" showIcon title={p.name} description={p.error} /> :
              <Typography.Text key={p.id}>{p.name} · {p.configs} کانفیگ پس از اعمال · {p.remove} مورد خارج از فهرست</Typography.Text>)}
          </Flex>
        ) : <Typography.Text>انتشار خودکار ادز طبق تنظیم هر پنل مقصد از سر گرفته می‌شود.</Typography.Text>}
      </Modal>
    </Flex>
  )
}
