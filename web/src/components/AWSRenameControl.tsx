import { useState } from 'react'
import { Alert, Button, Form, Input, Modal } from 'antd'
import { EditOutlined } from '@ant-design/icons'
import { serverAction, useAction, useJobs } from '../api/hooks'
import type { Job, Server } from '../api/types'

function requestedName(job: Job | undefined): string | undefined {
  if (!job) return undefined
  try {
    const { name } = JSON.parse(job.params)
    return typeof name === 'string' ? name : undefined
  } catch {
    return undefined
  }
}

export function AWSRenameControl({ server, onJob }: { server: Server, onJob: (job: Job) => void }) {
  const [open, setOpen] = useState(false)
  const [form] = Form.useForm<{ name: string }>()
  const { data } = useJobs(`server_id=${server.id}&kind=aws_rename&limit=1`)
  const latest = data?.[0]
  const retryName = requestedName(latest)
  const running = latest?.status === 'queued' || latest?.status === 'running'
  const rename = useAction((name: string) => serverAction(server.id, 'aws-rename', { name }), {
    success: 'تغییر نام در صف قرار گرفت',
    invalidate: [['jobs']],
    onSuccess: (job) => {
      setOpen(false)
      onJob(job)
    },
  })

  if (server.status === 'deleted' || server.status === 'deleting') return null

  const showError = latest?.status === 'failed' || latest?.status === 'canceled'
  return (
    <>
      <Button icon={<EditOutlined />} disabled={running} loading={rename.isPending}
        onClick={() => { rename.reset(); form.setFieldsValue({ name: server.name }); setOpen(true) }}>
        {running ? 'تغییر نام در حال انجام است' : 'تغییر نام'}
      </Button>
      {showError && (
        <Alert type="warning" showIcon title="همگام‌سازی نام کامل نشد" description={latest.error || 'کار تغییر نام متوقف شد.'}
          action={retryName ? <Button size="small" loading={rename.isPending} onClick={() => rename.mutate(retryName)}>تلاش دوباره</Button> : undefined} />
      )}
      <Modal title="تغییر نام سرور و کانفیگ‌ها" open={open} forceRender onCancel={() => setOpen(false)} onOk={() => form.submit()}
        okText="ذخیره" cancelText="انصراف" confirmLoading={rename.isPending}>
        <Form form={form} layout="vertical" onFinish={({ name }) => rename.mutate(name.trim())}>
          <Form.Item name="name" label="نام سرور" extra="شماره به انتهای همین نام در کانفیگ‌ها و پنل مقصد اضافه می‌شود."
            rules={[{ validator: (_, name: string | undefined) => {
              const value = name?.trim() ?? ''
              return value && Array.from(value).length <= 80 && !/\p{Cc}/u.test(value)
                ? Promise.resolve() : Promise.reject(new Error('نام سرور باید بین ۱ تا ۸۰ نویسه باشد'))
            } }]}>
            <Input autoFocus dir="auto" autoComplete="off" />
          </Form.Item>
          {rename.error && <Alert type="error" showIcon title={rename.error.message} />}
        </Form>
      </Modal>
    </>
  )
}
